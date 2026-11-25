"""Robot Framework library for the web app's browser tests. Needs no AWS.

It starts moto (a fake S3) in-process, seeds a fleet bucket with a year of reports, usage and
groups, starts bedrock-fleet serve against it with SQLite and the dev sign-in, and drives the pages
in headless Chromium with Playwright. Each app instance signs everyone in with fixed IdP groups, so
a global admin and a group admin are two instances.

    python3 lib/FleetWeb.py preview    the same data and two instances, until Ctrl-C (run.sh web-preview)
"""
import asyncio
import datetime as dt
import json
import os
import random
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
BIN = Path(os.environ.get("E2E_BIN", HERE / "bin"))

BUCKET = "bedrock-fleet-reports-111122223333"
REGION = "us-west-2"
GLOBAL_GROUP = "fleet-admins"
MODELS = ["claude-sonnet-4-5", "claude-opus-4-1", "claude-haiku-4-5", "claude-sonnet-4", "claude-3-7-sonnet"]

# account, id, home region, product, onboarded, monthly spend scale, how it ends (None: active).
SETUPS = [
    ("111122223333", "dev", "us-west-2", "ide", 24, 900, None),
    ("111122223333", "research", "us-east-1", "research", 9, 650, None),
    ("444455556666", "eu", "eu-central-1", "support-bot", 18, 700, None),
    ("444455556666", "euold", "eu-west-1", "support-bot", 6, 200, ("uninstalled", 4)),
    ("777788889999", "apac", "ap-northeast-1", "ide", 12, 400, None),
    ("777788889999", "apacold", "ap-southeast-2", "ide", 5, 150, ("moved", 3)),
]
GROUPS = [
    ("platform-team", ["111122223333"], ["fleet-platform"]),
    ("eu-products", ["444455556666"], ["fleet-eu"]),
    ("apac", ["777788889999"], ["fleet-apac"]),
]
ACCOUNT_NAMES = "111122223333=platform,444455556666=eu-products,777788889999=apac"
CROSS = {"us-west-2": ["us-east-1", "us-east-2"], "us-east-1": ["us-west-2"], "eu-central-1": ["eu-west-1", "eu-west-3"],
         "eu-west-1": ["eu-central-1"], "ap-northeast-1": ["ap-northeast-3"], "ap-southeast-2": ["ap-southeast-4"]}


def _iso(t):
    return t.strftime("%Y-%m-%dT%H:%M:%SZ")


def _months(now, n):
    y, m = now.year, now.month
    out = []
    for _ in range(n):
        out.append(f"{y:04d}-{m:02d}")
        y, m = (y, m - 1) if m > 1 else (y - 1, 12)
    return out[::-1]


def _days_in(month):
    y, m = map(int, month.split("-"))
    nxt = dt.date(y + (m == 12), m % 12 + 1, 1)
    return (nxt - dt.date(y, m, 1)).days


def _slices(rng, total, keys, weights, users):
    w = [x * rng.uniform(0.8, 1.2) for x in weights]
    s = sum(w)
    return [{"key": k, "active_users": max(1, round(users * x / s + 0.4)), "tracked_usd": round(total * x / s, 2)}
            for k, x in zip(keys, w)]


def _model_weights(mi):
    # The ranking shifts over the year: sonnet-4 fades, sonnet-4-5 and haiku-4-5 arrive.
    return [0.2 + mi * 0.07, 0.25, max(0.0, mi - 5) * 0.05, max(0.05, 0.6 - mi * 0.05), max(0.0, 0.35 - mi * 0.04)]


def fleet_objects(now=None):
    """The seeded bucket: object key to JSON body. Deterministic for a given now."""
    now = now or dt.datetime.now(dt.timezone.utc)
    rng = random.Random(42)
    months = _months(now, 12)
    cur = months[-1]
    objs = {}
    for acc, sid, region, product, onboarded, scale, end in SETUPS:
        regions = [region] + CROSS[region]
        rweights = [0.7] + [0.3 / len(CROSS[region])] * len(CROSS[region])
        last = len(months) - 1 - end[1] if end else len(months) - 1
        month_total = 0.0
        for mi, month in enumerate(months[: last + 1]):
            ndays = _days_in(month)
            if month == cur:
                ndays = now.day - 1
            if ndays <= 0:
                continue
            mw = _model_weights(mi)
            keys = [k for k, x in zip(MODELS, mw) if x > 0]
            ws = [x for x in mw if x > 0]
            growth = 0.6 + 0.4 * mi / 11
            days, total, peak = [], 0.0, 0
            for d in range(1, ndays + 1):
                date = f"{month}-{d:02d}"
                weekday = dt.date.fromisoformat(date).weekday()
                usd = round(scale * growth / 30 * rng.uniform(0.6, 1.4) * (0.35 if weekday >= 5 else 1.0), 2)
                active = max(1, round(onboarded * rng.uniform(0.4, 0.8) * (0.4 if weekday >= 5 else 1.0)))
                peak = max(peak, active)
                p = {"product": product, "active_users": active, "tracked_usd": usd,
                     "regions": _slices(rng, usd, regions, rweights, active),
                     "models": _slices(rng, usd, keys, ws, active)}
                days.append({"date": date, "active_users": active, "tracked_usd": usd, "products": [p]})
                total += usd
            total = round(total, 2)
            active = min(onboarded, round(peak * 1.3))
            asof = now - dt.timedelta(hours=6) if month == cur else dt.datetime.fromisoformat(month + "-01T00:00:00+00:00") + dt.timedelta(days=_days_in(month) + 1)
            objs[f"{acc}/{sid}/usage/{month}.json"] = {
                "schema": 1, "account": acc, "id": sid, "month": month, "as_of": _iso(asof), "days": days,
                "products": [{"product": product, "active_users": active, "onboarded": onboarded, "tracked_usd": total,
                              "regions": _slices(rng, total, regions, rweights, active),
                              "models": _slices(rng, total, keys, ws, active)}]}
            month_total = total
        month = months[last]
        set_up = onboarded - 2
        people = []
        for i in range(onboarded):
            spend = round(month_total / onboarded * rng.uniform(0.3, 1.7), 2)
            people.append({"email": f"{sid}-user{i + 1:02d}@example.com", "kind": "sso" if i % 7 else "iam-user",
                           "product": product, "set_up": i < set_up, "paused": i == 0 and sid == "dev",
                           "spend_usd": spend if not end else 0, "limit_usd": 100.0, "regions": regions[: 1 + i % 2]})
        near = sum(1 for p in people if p["spend_usd"] >= 80)
        reported = now - (dt.timedelta(days=3) if sid == "apac" else dt.timedelta(hours=1))
        if end:
            reported = dt.datetime.fromisoformat(month + "-15T10:00:00+00:00")
        report = {
            "schema": 1, "account": acc, "id": sid, "region": region, "version": "1.4.0", "product": product,
            "status": end[0] if end else "active", "source": {"uninstalled": "uninstall", "moved": "move"}.get(end[0] if end else "", "lambda"),
            "reported_at": _iso(reported),
            "defaults": {"limit_usd": 100.0, "pause_at_percent": 100, "alert_at_percent": [50, 80]},
            "models": [], "web_search": sid == "research",
            "users": {"onboarded": onboarded, "set_up": set_up, "paused": 1 if sid == "dev" else 0,
                      "iam_users": sum(1 for p in people if p["kind"] == "iam-user"), "near_limit": near},
            "month": month, "spend_usd": month_total if not end else 0,
            "products": [{"product": product, "users": {"onboarded": onboarded, "set_up": set_up, "paused": 0, "iam_users": 0},
                          "spend_usd": month_total if not end else 0}],
            "include_emails": True, "people": people}
        if end and end[0] == "moved":
            report["moved_to"] = "apac"
        objs[f"{acc}/{sid}.json"] = report
    for name, members, idp in GROUPS:
        objs[f"_groups/{name}.json"] = {"schema": 1, "name": name, "members": members,
                                        "readers": [f"arn:aws:iam::{members[0]}:role/fleet-reader"], "idp_groups": idp,
                                        "access_point": "bedrock-" + name, "updated_at": _iso(now - dt.timedelta(days=20))}
    return objs


def _free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def _get(url, timeout=5):
    """GET without following redirects: (status, Location header, body)."""
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *a, **k):
            return None
    try:
        r = urllib.request.build_opener(NoRedirect).open(url, timeout=timeout)
        return r.status, r.headers.get("Location", ""), r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.headers.get("Location", ""), e.read().decode(errors="replace")


class Fleet:
    """moto with the seeded bucket, and bedrock-fleet instances reading it."""

    def __init__(self, workdir):
        self.work = Path(workdir)
        self.work.mkdir(parents=True, exist_ok=True)
        self.moto = None
        self.endpoint = ""
        self.apps = {}

    def start_bucket(self, port=0):
        import boto3
        from moto.server import ThreadedMotoServer
        port = port or _free_port()
        self.moto = ThreadedMotoServer(ip_address="127.0.0.1", port=port, verbose=False)
        self.moto.start()
        self.endpoint = f"http://127.0.0.1:{port}"
        s3 = boto3.client("s3", region_name=REGION, endpoint_url=self.endpoint,
                          aws_access_key_id="test", aws_secret_access_key="test")
        s3.create_bucket(Bucket=BUCKET, CreateBucketConfiguration={"LocationConstraint": REGION})
        objs = fleet_objects()
        for key, body in objs.items():
            s3.put_object(Bucket=BUCKET, Key=key, Body=json.dumps(body).encode(), ContentType="application/json")
        return len(objs)

    def start_app(self, name, groups, port=0, base=""):
        """Starts bedrock-fleet serve on 127.0.0.1:port, signing everyone in with groups (comma-separated).

        base is the URL the browser uses, http://127.0.0.1:<port> by default. Returns it.
        """
        port = port or _free_port()
        base = base or f"http://127.0.0.1:{port}"
        env = {k: v for k, v in os.environ.items() if not k.startswith(("AWS_", "BEDROCK_FLEET_"))}
        env.update({
            "AWS_ENDPOINT_URL": self.endpoint, "AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test",
            "AWS_CONFIG_FILE": "/dev/null", "AWS_SHARED_CREDENTIALS_FILE": "/dev/null", "AWS_EC2_METADATA_DISABLED": "true",
            "BEDROCK_FLEET_REGION": REGION, "BEDROCK_FLEET_BUCKET": BUCKET,
            "BEDROCK_FLEET_DATABASE_URL": f"sqlite:{self.work / (name + '.db')}",
            "BEDROCK_FLEET_BASE_URL": base, "BEDROCK_FLEET_LISTEN": f"127.0.0.1:{port}",
            "BEDROCK_FLEET_SESSION_SECRET": secrets.token_hex(16),
            "BEDROCK_FLEET_GLOBAL_IDP_GROUPS": GLOBAL_GROUP, "BEDROCK_FLEET_DEV_IDP_GROUPS": groups,
            "BEDROCK_FLEET_DISCOVER_QUEUE": "false", "BEDROCK_FLEET_ACCOUNT_NAMES": ACCOUNT_NAMES,
        })
        log = open(self.work / f"{name}.log", "wb")
        proc = subprocess.Popen([str(BIN / "bedrock-fleet"), "serve"], env=env, stdout=log, stderr=subprocess.STDOUT)
        self.apps[name] = (proc, log, base)
        deadline = time.time() + 60
        while time.time() < deadline:
            if proc.poll() is not None:
                raise RuntimeError(f"bedrock-fleet {name} exited {proc.returncode}:\n" + (self.work / f"{name}.log").read_text())
            try:
                if _get(f"http://127.0.0.1:{port}/readyz", 2)[0] == 200:
                    return base
            except OSError:
                pass
            time.sleep(0.3)
        raise RuntimeError(f"bedrock-fleet {name} not ready in 60 s:\n" + (self.work / f"{name}.log").read_text())

    def stop(self):
        for proc, log, _ in self.apps.values():
            proc.terminate()
            try:
                proc.wait(10)
            except subprocess.TimeoutExpired:
                proc.kill()
            log.close()
        self.apps = {}
        if self.moto:
            self.moto.stop()
            self.moto = None


class FleetWeb:
    """Keywords: the fake fleet, the app instances and a headless browser."""

    ROBOT_LIBRARY_SCOPE = "SUITE"

    def __init__(self):
        self.fleet = None
        self.pw = None
        self.browser = None
        self.contexts = {}
        self.page = None
        self.errors = []

    # --- the fleet and the app

    def start_fake_fleet(self):
        """Starts moto with the seeded bucket. Returns the number of objects."""
        from robot.libraries.BuiltIn import BuiltIn
        out = Path(BuiltIn().get_variable_value("${OUTPUT DIR}")) / "web"
        self.fleet = Fleet(out)
        return self.fleet.start_bucket()

    def start_web_app(self, name, groups):
        """Starts bedrock-fleet serve as `name`, signing everyone in with IdP `groups`. Returns its base URL."""
        return self.fleet.start_app(name, groups)

    def stop_everything(self):
        for c in self.contexts.values():
            c.close()
        self.contexts = {}
        if self.browser:
            self.browser.close()
        if self.pw:
            self.pw.stop()
        self.browser = self.pw = None
        if self.fleet:
            self.fleet.stop()

    def get_without_session(self, path, app="global"):
        """GETs path with no cookie; returns the status and the Location header."""
        status, location, _ = _get(self.fleet.apps[app][2] + path)
        return status, location

    # --- the browser

    def sign_in_as(self, app, path="/", color_scheme="light"):
        """Opens a browser session on instance `app` (its own cookies) through the dev sign-in, at path."""
        from playwright.sync_api import sync_playwright
        if not self.pw:
            self.pw = sync_playwright().start()
            self.browser = self.pw.chromium.launch()
        if app in self.contexts:
            self.contexts.pop(app).close()
        ctx = self.browser.new_context(viewport={"width": 1440, "height": 900}, color_scheme=color_scheme,
                                       accept_downloads=True)
        ctx.set_default_timeout(15000)
        self.contexts[app] = ctx
        self.page = ctx.new_page()
        self.errors = []
        self.page.on("console", lambda m: m.type == "error" and self.errors.append(f"console: {m.text}"))
        self.page.on("pageerror", lambda e: self.errors.append(f"page error: {e}"))
        self.page.on("requestfailed", lambda r: self.errors.append(f"request failed: {r.url} {r.failure}"))
        self.base = self.fleet.apps[app][2]
        self.page.goto(f"{self.base}/login?next={urllib.request.quote(path, safe='')}")
        self.page.wait_for_load_state("load")

    def go_to(self, path):
        r = self.page.goto(self.base + path)
        self.page.wait_for_load_state("load")
        return r.status if r else 0

    def reload_page(self):
        self.page.reload()
        self.page.wait_for_load_state("load")

    def current_path(self):
        """The current URL without the base: path and query."""
        return self.page.url[len(self.base):]

    def get_text(self, selector):
        return self.page.locator(selector).first.inner_text()

    def get_texts(self, selector):
        return self.page.locator(selector).all_inner_texts()

    def get_attribute(self, selector, name):
        return self.page.locator(selector).first.get_attribute(name)

    def count_elements(self, selector):
        return self.page.locator(selector).count()

    def page_should_contain(self, text):
        self.page.get_by_text(text, exact=False).first.wait_for(state="attached")

    def click(self, selector):
        self.page.locator(selector).first.click()
        self.page.wait_for_load_state("load")

    def click_and_wait_for_navigation(self, selector):
        with self.page.expect_navigation():
            self.page.locator(selector).first.click()
        self.page.wait_for_load_state("load")

    def select_and_wait_for_navigation(self, selector, value):
        """Picks value in an autosubmitting select, which loads the page again."""
        with self.page.expect_navigation():
            self.page.locator(selector).first.select_option(value)
        self.page.wait_for_load_state("load")

    def fill(self, selector, value):
        self.page.locator(selector).first.fill(value)

    def option_values(self, selector):
        return self.page.locator(selector + " option").evaluate_all("os => os.map(o => o.value)")

    def charts_should_render(self):
        """Every chart card gets an ECharts SVG with drawn paths. Returns the number of charts."""
        cards = self.page.locator("[data-chart]")
        n = cards.count()
        if n == 0:
            raise AssertionError("no charts on " + self.page.url)
        for i in range(n):
            plot = cards.nth(i).locator(".plot svg path")
            plot.first.wait_for(state="attached")
        self.page.wait_for_timeout(500)  # the charts animate for 250 ms
        return n

    def pop_browser_errors(self):
        """Returns the browser errors so far and forgets them."""
        errs, self.errors = self.errors, []
        return errs

    def cookie_names(self):
        return [c["name"] for c in self.page.context.cookies()]

    def no_browser_errors(self):
        """Fails on any console error (CSP violations included), uncaught error or failed request so far."""
        errs, self.errors = self.errors, []
        if errs:
            raise AssertionError("browser errors:\n" + "\n".join(errs))

    def download(self, selector):
        """Clicks a download link; returns the file's text and its suggested name."""
        with self.page.expect_download() as d:
            self.page.locator(selector).first.click()
        dl = d.value
        return Path(dl.path()).read_text(), dl.suggested_filename

    def run_javascript(self, js):
        return self.page.evaluate(js)

    def take_screenshot(self, name):
        from robot.api import logger
        from robot.libraries.BuiltIn import BuiltIn
        out = Path(BuiltIn().get_variable_value("${OUTPUT DIR}")) / f"{name}.png"
        self.page.screenshot(path=str(out), full_page=True)
        logger.info(f'<img src="{out.name}" width="720">', html=True)


async def _forward(listen_port, target_port):
    async def pipe(r, w):
        try:
            while data := await r.read(65536):
                w.write(data)
                await w.drain()
        finally:
            w.close()

    async def handle(r, w):
        try:
            tr, tw = await asyncio.open_connection("127.0.0.1", target_port)
        except OSError:
            w.close()
            return
        await asyncio.gather(pipe(r, tw), pipe(tr, w), return_exceptions=True)

    server = await asyncio.start_server(handle, "0.0.0.0", listen_port)
    async with server:
        await server.serve_forever()


def preview():
    """Two instances on the seeded data: a global admin and a platform-team group admin.

    The dev sign-in listens on 127.0.0.1 only, so in a container (PREVIEW_FORWARD=1) each app listens
    on port+10000 and the port is forwarded to it from 0.0.0.0; run.sh publishes the ports on the
    host's 127.0.0.1 only. The two instances use different host names, 127.0.0.1 and localhost, so
    their session cookies don't overwrite each other in one browser.
    """
    forward = os.environ.get("PREVIEW_FORWARD") == "1"
    apps = [("global", GLOBAL_GROUP, int(os.environ.get("PREVIEW_PORT", "8088")), "127.0.0.1"),
            ("group", "fleet-platform", int(os.environ.get("PREVIEW_GROUP_PORT", "8089")), "localhost")]
    fleet = Fleet(tempfile.mkdtemp(prefix="fleet-preview-"))
    stop = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    try:
        n = fleet.start_bucket()
        for name, groups, port, host in apps:
            fleet.start_app(name, groups, port + 10000 if forward else port, base=f"http://{host}:{port}")
        if forward:
            loop = asyncio.new_event_loop()
            threading.Thread(target=loop.run_forever, daemon=True).start()
            for _, _, port, _ in apps:
                asyncio.run_coroutine_threadsafe(_forward(port, port + 10000), loop)
        print(f"Seeded {n} objects into s3://{BUCKET} (moto at {fleet.endpoint}).")
        print(f"Global admin:                http://127.0.0.1:{apps[0][2]}/")
        print(f"Group admin (platform-team): http://localhost:{apps[1][2]}/")
        print("Logs and databases:", fleet.work, "  Ctrl-C stops.", flush=True)
        stop.wait()
    except KeyboardInterrupt:
        pass
    finally:
        fleet.stop()


if __name__ == "__main__":
    if sys.argv[1:] != ["preview"]:
        sys.exit("usage: FleetWeb.py preview")
    preview()
