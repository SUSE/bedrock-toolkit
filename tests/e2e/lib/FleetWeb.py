"""Robot Framework library for the web app's browser tests. Needs no AWS.

It starts moto (a fake S3) in-process, seeds a fleet bucket with a year of reports, usage and
groups, starts bedrock-fleet-web serve against it with SQLite, and drives the pages in headless Chromium
with Playwright. With the dev sign-in, each app instance signs everyone in as one fixed IAM role, so
a global admin and a group admin are two instances. The AWS sign-in instance checks sign-in requests
with a fake STS started here, which knows a few access keys: bedrock-fleet web login --no-browser
signs one in and the browser opens the link it prints.

    python3 lib/FleetWeb.py preview    the same data and two instances, until Ctrl-C (run.sh web-preview)
"""
import asyncio
import datetime as dt
import json
import os
import random
import re
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
BIN = Path(os.environ.get("E2E_BIN", HERE / "bin"))

BUCKET = "bedrock-fleet-reports-111122223333"
REGION = "us-west-2"
GLOBAL_ROLES = "arn:aws:iam::111122223333:role/AWSReservedSSO_FleetAdmin_*"


def role(account, name):
    return f"arn:aws:iam::{account}:role/{name}"


# The dev sign-in's role of each kind of admin, and the AWS sign-in's identities: the fake STS's
# access key ID, by level, signs in as this ARN.
DEV_ROLES = {
    "global": role("111122223333", "AWSReservedSSO_FleetAdmin_0a1b2c"),
    "group": role("111122223333", "fleet-platform"),
    "account": role("777788889999", "fleet-apac-admins"),
    "setup": role("444455556666", "fleet-eu-dev"),
    # Bedrock users of the dev setup, for My usage: one active, one paused (preview only).
    "user": role("111122223333", "bedrock-user-dev-dev-user02"),
    "paused": role("111122223333", "bedrock-user-dev-dev-user01"),
}
STS_KEYS = {
    "AKIDGLOBAL": "arn:aws:sts::111122223333:assumed-role/AWSReservedSSO_FleetAdmin_0a1b2c/achen@example.com",
    "AKIDGROUP": "arn:aws:sts::111122223333:assumed-role/fleet-platform/pat@example.com",
    "AKIDACCOUNT": "arn:aws:sts::777788889999:assumed-role/fleet-apac-admins/frank@example.com",
    "AKIDSETUP": "arn:aws:sts::444455556666:assumed-role/fleet-eu-dev/erin@example.com",
    "AKIDAPPLY": "arn:aws:sts::111122223333:assumed-role/apply-dev-admin/team-dev@example.com",
    "AKIDUSER": "arn:aws:sts::111122223333:assumed-role/bedrock-user-dev-dev-user02/dev-user02@example.com",
    "AKIDNONE": "arn:aws:sts::111122223333:assumed-role/ReadOnly/dave@example.com",
}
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
# (name, member accounts, reader role names in the first member's account)
GROUPS = [
    ("platform-team", ["111122223333"], ["fleet-platform"]),
    ("eu-products", ["444455556666"], ["fleet-eu"]),
    ("apac", ["777788889999"], ["fleet-apac"]),
]
# Account admins (web app only): (account, name, account-wide role names, {setup ID: role names})
ACCOUNT_ADMINS = [("777788889999", "apac-ide", ["fleet-apac-admins"], {}),
                  ("444455556666", "", [], {"eu": ["fleet-eu-dev"]})]
# How many of each setup's users have their own spend in the usage files (My usage).
TRACKED_PEOPLE = 3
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
                ndays = max(now.day - 1, 1)  # on the 1st, today so far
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
            people_usage = []
            for i in range(TRACKED_PEOPLE):
                share = rng.uniform(0.02, 0.08)
                pdays = [{"date": d["date"], "usd": round(d["tracked_usd"] * share, 2)} for d in days]
                people_usage.append({"role": f"bedrock-user-{sid}-{sid}-user{i + 1:02d}",
                                     "tracked_usd": round(sum(x["usd"] for x in pdays), 2), "days": pdays,
                                     "models": [{"key": k, "usd": round(total * share * x / sum(ws), 2)} for k, x in zip(keys, ws)]})
            asof = now - dt.timedelta(hours=6) if month == cur else dt.datetime.fromisoformat(month + "-01T00:00:00+00:00") + dt.timedelta(days=_days_in(month) + 1)
            # The daily run wrote the file an hour ago from an export AWS wrote two hours ago.
            updated, export = (now - dt.timedelta(hours=1), now - dt.timedelta(hours=2)) if month == cur else (asof, asof)
            if sid == "research" and month == cur:
                asof = now - dt.timedelta(days=9)  # little use: its last charge is old, its file fresh
            objs[f"{acc}/{sid}/usage/{month}.json"] = {
                "schema": 1, "account": acc, "id": sid, "month": month, "as_of": _iso(asof),
                "updated_at": _iso(updated), "export_at": _iso(export), "days": days,
                "products": [{"product": product, "active_users": active, "onboarded": onboarded, "tracked_usd": total,
                              "regions": _slices(rng, total, regions, rweights, active),
                              "models": _slices(rng, total, keys, ws, active)}],
                "people": people_usage}
            month_total = total
        month = months[last]
        set_up = onboarded - 2
        people = []
        for i in range(onboarded):
            spend = round(month_total / onboarded * rng.uniform(0.3, 1.7), 2)
            people.append({"email": f"{sid}-user{i + 1:02d}@example.com", "role": f"bedrock-user-{sid}-{sid}-user{i + 1:02d}", "kind": "sso" if i % 7 else "iam-user",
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
        if acc == "111122223333" and sid == "dev":
            report["export_readers"] = ["research"]
            report["admin_roles"] = [role("111122223333", "apply-dev-admin")]
        elif acc == "111122223333" and sid == "research":
            report["shared_with"] = "dev"
        objs[f"{acc}/{sid}.json"] = report
    for name, members, readers in GROUPS:
        objs[f"_groups/{name}.json"] = {"schema": 1, "name": name, "members": members,
                                        "readers": [role(members[0], r) for r in readers],
                                        "access_point": "bedrock-" + name, "updated_at": _iso(now - dt.timedelta(days=20))}
    for acc, name, roles, setups in ACCOUNT_ADMINS:
        m = {"schema": 1, "account": acc, "updated_at": _iso(now - dt.timedelta(days=10))}
        if name:
            m["name"] = name
        if roles:
            m["roles"] = [role(acc, r) for r in roles]
        if setups:
            m["setups"] = {sid: {"roles": [role(acc, r) for r in rs]} for sid, rs in setups.items()}
        objs[f"_accounts/{acc}.json"] = m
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
    """moto with the seeded bucket, and bedrock-fleet-web instances reading it."""

    def __init__(self, workdir):
        self.work = Path(workdir)
        self.work.mkdir(parents=True, exist_ok=True)
        # Each run starts with empty databases, not an earlier run's in the same output directory.
        for db in self.work.glob("*.db*"):
            db.unlink()
        self.moto = None
        self.endpoint = ""
        self.apps = {}
        self.sts = None
        self.sts_url = ""

    def start_bucket(self, port=0):
        import boto3
        from moto.server import ThreadedMotoServer
        port = port or _free_port()
        self.moto = ThreadedMotoServer(ip_address="127.0.0.1", port=port, verbose=False)
        self.moto.start()
        self.endpoint = f"http://127.0.0.1:{port}"
        # moto keeps its state per process: start empty when an earlier suite used it.
        urllib.request.urlopen(urllib.request.Request(self.endpoint + "/moto-api/reset", method="POST"), timeout=10).close()
        s3 = boto3.client("s3", region_name=REGION, endpoint_url=self.endpoint,
                          aws_access_key_id="test", aws_secret_access_key="test")
        s3.create_bucket(Bucket=BUCKET, CreateBucketConfiguration={"LocationConstraint": REGION})
        objs = fleet_objects()
        for key, body in objs.items():
            s3.put_object(Bucket=BUCKET, Key=key, Body=json.dumps(body).encode(), ContentType="application/json")
        return len(objs)

    def start_app(self, name, dev_role, port=0, base="", sts="", now=""):
        """Starts bedrock-fleet-web serve on 127.0.0.1:port, signing everyone in as dev_role (an IAM role ARN).

        With sts (the fake STS's URL), it uses the AWS sign-in instead, and dev_role is ignored.
        now (RFC 3339) pins the app's clock (BEDROCK_FLEET_NOW).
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
            "BEDROCK_FLEET_GLOBAL_ROLES": GLOBAL_ROLES, "BEDROCK_FLEET_DEV_ROLE": dev_role,
            "BEDROCK_FLEET_DISCOVER_QUEUE": "false", "BEDROCK_FLEET_ACCOUNT_NAMES": ACCOUNT_NAMES,
        })
        if now:
            env["BEDROCK_FLEET_NOW"] = now
        if sts:
            del env["BEDROCK_FLEET_DEV_ROLE"]
            env["BEDROCK_FLEET_STS_ENDPOINT"] = sts
        log = open(self.work / f"{name}.log", "wb")
        proc = subprocess.Popen([str(BIN / "bedrock-fleet-web"), "serve"], env=env, stdout=log, stderr=subprocess.STDOUT)
        self.apps[name] = (proc, log, base)
        deadline = time.time() + 60
        while time.time() < deadline:
            if proc.poll() is not None:
                raise RuntimeError(f"bedrock-fleet-web {name} exited {proc.returncode}:\n" + (self.work / f"{name}.log").read_text())
            try:
                # Ready, and synced once: a new database is ready before the bucket is read.
                if _get(f"http://127.0.0.1:{port}/readyz", 2)[0] == 200 and \
                        json.loads(_get(f"http://127.0.0.1:{port}/healthz", 2)[2]).get("ingest", {}).get("last_sync"):
                    return base
            except OSError:
                pass
            time.sleep(0.3)
        raise RuntimeError(f"bedrock-fleet-web {name} not ready in 60 s:\n" + (self.work / f"{name}.log").read_text())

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
        if self.sts:
            self.sts.shutdown()
            self.sts.server_close()
            self.sts = None

    def start_sts(self):
        """Starts the fake STS; returns its URL. It answers GetCallerIdentity for the access key
        that signed the request (STS_KEYS), without checking the signature (the Go unit tests do),
        and refuses unknown keys like STS does."""
        from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", "0"))).decode()
                m = re.search(r"Credential=([A-Z0-9]+)/", self.headers.get("Authorization", ""))
                arn = STS_KEYS.get(m.group(1)) if m else None
                if body != "Action=GetCallerIdentity&Version=2011-06-15" or not self.headers.get("Host", "").startswith("sts."):
                    arn = None
                if not arn:
                    out, code = ("<ErrorResponse><Error><Code>InvalidClientTokenId</Code>"
                                 "<Message>The security token included in the request is invalid.</Message></Error></ErrorResponse>"), 403
                else:
                    acct = arn.split(":")[4]
                    out, code = (f"<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>{arn}</Arn>"
                                 f"<UserId>AROAEXAMPLE:{arn.rsplit('/', 1)[1]}</UserId><Account>{acct}</Account>"
                                 "</GetCallerIdentityResult></GetCallerIdentityResponse>"), 200
                data = out.encode()
                self.send_response(code)
                self.send_header("Content-Type", "text/xml")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *a):
                pass

        self.sts = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.sts.serve_forever, daemon=True).start()
        self.sts_url = f"http://127.0.0.1:{self.sts.server_address[1]}"
        return self.sts_url


class FleetWeb:
    """Keywords: the fake fleet, the app instances and a headless browser."""

    ROBOT_LIBRARY_SCOPE = "SUITE"

    def __init__(self):
        self.fleet = None
        self.pw = None
        self.browser = None
        # Browser sessions by name: each its own context (cookies), page and app.
        self.sessions = {}
        self.page = None
        self.base = ""
        # Usage files hide_usage_of took out of the bucket, by key.
        self.hidden = {}
        self.errors = []

    # --- the fleet and the app

    def start_fake_fleet(self):
        """Starts moto with the seeded bucket. Returns the number of objects."""
        from robot.libraries.BuiltIn import BuiltIn
        out = Path(BuiltIn().get_variable_value("${OUTPUT DIR}")) / "web"
        self.fleet = Fleet(out)
        return self.fleet.start_bucket()

    def start_web_app(self, name, level=None, now=""):
        """Starts bedrock-fleet-web serve as `name`, signing everyone in as the dev role of `level`
        (global, group, account or setup; default name), its clock at `now` (RFC 3339) if given.
        Returns its base URL."""
        return self.fleet.start_app(name, DEV_ROLES[level or name], now=now)

    def stop_web_app(self, name):
        """Stops instance `name`."""
        proc, log, _ = self.fleet.apps.pop(name)
        proc.terminate()
        proc.wait(10)
        log.close()

    def first_of_next_month(self):
        """09:00 UTC on the 1st of next month (RFC 3339): nothing of that month is billed yet."""
        now = dt.datetime.now(dt.timezone.utc)
        y, m = (now.year + 1, 1) if now.month == 12 else (now.year, now.month + 1)
        return f"{y:04d}-{m:02d}-01T09:00:00Z"

    def hide_usage_of(self, setup):
        """Moves `setup`'s usage file of this month aside, as if its daily run never sent it."""
        s3, key = self._usage_key(setup)
        self.hidden[key] = s3.get_object(Bucket=BUCKET, Key=key)["Body"].read()
        s3.delete_object(Bucket=BUCKET, Key=key)

    def restore_usage_of(self, setup):
        """Puts back the usage file hide_usage_of moved aside."""
        s3, key = self._usage_key(setup)
        s3.put_object(Bucket=BUCKET, Key=key, Body=self.hidden.pop(key), ContentType="application/json")

    def _usage_key(self, setup):
        import boto3
        s3 = boto3.client("s3", region_name=REGION, endpoint_url=self.fleet.endpoint,
                          aws_access_key_id="test", aws_secret_access_key="test")
        acc = next(a for a, sid, *_ in SETUPS if sid == setup)
        return s3, f"{acc}/{setup}/usage/{dt.datetime.now(dt.timezone.utc):%Y-%m}.json"

    def start_web_app_with_aws_sign_in(self, name):
        """Starts the fake STS and bedrock-fleet-web serve as `name` with the AWS sign-in checked by
        it. Returns its base URL."""
        return self.fleet.start_app(name, "", sts=self.fleet.sts_url or self.fleet.start_sts())

    def add_sign_ins(self, name, count):
        """Adds count sign-in events to app `name`'s database, an hour apart going back from now:
        every third refused (mallory, no role), the others a global admin (dana) and a group admin
        (pat) in turn, each through a proxy. The app reads them on the next page."""
        import sqlite3
        db = sqlite3.connect(self.fleet.work / f"{name}.db", timeout=10)
        now = int(time.time() * 1000)
        people = [("denied", "mallory@example.com", "none"), ("sign-in", "dana@example.com", "global"),
                  ("sign-in", "pat@example.com", "group:platform-team")]
        with db:
            for i in range(int(count)):
                event, email, roles = people[i % 3]
                ip = f"203.0.113.{i % 250 + 1}"
                db.execute("INSERT INTO fleet_audit (at, event, subject, email, roles, ip, remote, detail) VALUES (?, ?, ?, ?, ?, ?, ?, '')",
                           (now - (i + 1) * 3_600_000, event, "s-" + email, email, roles, ip, f"10.0.0.2:5555 (forwarded for {ip})"))
        db.close()

    def stop_everything(self):
        for s in self.sessions.values():
            s["ctx"].close()
        self.sessions = {}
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

    def _open_session(self, name, app, color_scheme="light", scale=1):
        """A new browser session `name` (its own cookies) on instance `app`, made current."""
        from playwright.sync_api import sync_playwright
        if not self.pw:
            self.pw = sync_playwright().start()
            self.browser = self.pw.chromium.launch()
        if name in self.sessions:
            self.sessions.pop(name)["ctx"].close()
        ctx = self.browser.new_context(viewport={"width": 1440, "height": 900}, color_scheme=color_scheme,
                                       device_scale_factor=float(scale), accept_downloads=True)
        ctx.set_default_timeout(15000)
        page = ctx.new_page()
        page.on("console", lambda m: m.type == "error" and self.errors.append(f"console: {m.text}"))
        page.on("pageerror", lambda e: self.errors.append(f"page error: {e}"))
        page.on("requestfailed", lambda r: self.errors.append(f"request failed: {r.url} {r.failure}"))
        self.sessions[name] = {"ctx": ctx, "page": page, "base": self.fleet.apps[app][2]}
        self.switch_to_session(name)

    def switch_to_session(self, name):
        s = self.sessions[name]
        self.page, self.base = s["page"], s["base"]

    def sign_in_as(self, app, path="/", color_scheme="light", scale=1):
        """Opens a browser session on instance `app` (its own cookies) through the dev sign-in, at path.
        scale is the device pixel ratio (2 for a Retina screen)."""
        self.errors = []
        self._open_session(app, app, color_scheme, scale)
        self.page.goto(f"{self.base}/login?next={urllib.request.quote(path, safe='')}")
        self.page.wait_for_load_state("load")

    # Which CLI each STS_KEYS entry signs in with: each CLI narrows to its own view.
    _CLI_FOR_KEY = {
        "AKIDUSER": "bedrock",
    }

    def web_login(self, app, key, *args, cli=None):
        """Runs `<cli> web login --no-browser` against instance `app` with the fake STS's access
        key `key` (STS_KEYS). Defaults to the CLI matching `key`'s role. Returns exit code and output."""
        bin_name = cli or self._CLI_FOR_KEY.get(key, "bedrock-fleet")
        env = {k: v for k, v in os.environ.items() if not k.startswith(("AWS_", "BEDROCK_FLEET_"))}
        env.update({"AWS_ACCESS_KEY_ID": key, "AWS_SECRET_ACCESS_KEY": "fake-secret", "AWS_REGION": REGION,
                    "AWS_CONFIG_FILE": "/dev/null", "AWS_SHARED_CREDENTIALS_FILE": "/dev/null",
                    "AWS_EC2_METADATA_DISABLED": "true", "HOME": str(self.fleet.work)})
        r = subprocess.run([str(BIN / bin_name), "web", "login", "--no-browser", *args, self.fleet.apps[app][2]],
                           env=env, capture_output=True, text=True, timeout=60, cwd=str(self.fleet.work))
        return r.returncode, r.stdout + r.stderr

    def set_daily_run_of(self, setup, hours_ago):
        """Rewrites `setup`'s usage file of this month as if its daily run last wrote it hours_ago,
        and its report as if bedrock-admin apply (1.2.0) refreshed it an hour ago."""
        import boto3
        s3 = boto3.client("s3", region_name=REGION, endpoint_url=self.fleet.endpoint,
                          aws_access_key_id="test", aws_secret_access_key="test")
        now = dt.datetime.now(dt.timezone.utc)
        acc = next(a for a, sid, *_ in SETUPS if sid == setup)
        key = f"{acc}/{setup}/usage/{now:%Y-%m}.json"
        u = json.loads(s3.get_object(Bucket=BUCKET, Key=key)["Body"].read())
        u["updated_at"] = u["export_at"] = _iso(now - dt.timedelta(hours=float(hours_ago)))
        s3.put_object(Bucket=BUCKET, Key=key, Body=json.dumps(u).encode(), ContentType="application/json")
        rep = json.loads(s3.get_object(Bucket=BUCKET, Key=f"{acc}/{setup}.json")["Body"].read())
        stale = float(hours_ago) > 48
        rep["source"], rep["version"] = ("apply", "1.2.0") if stale else ("lambda", "1.4.0")
        s3.put_object(Bucket=BUCKET, Key=f"{acc}/{setup}.json", Body=json.dumps(rep).encode(), ContentType="application/json")

    def set_setup_display_id(self, setup, display_id=""):
        """Sets or clears display_id on `setup`'s report object in the fake S3 bucket."""
        import boto3
        s3 = boto3.client("s3", region_name=REGION, endpoint_url=self.fleet.endpoint,
                          aws_access_key_id="test", aws_secret_access_key="test")
        acc = next(a for a, sid, *_ in SETUPS if sid == setup)
        key = f"{acc}/{setup}.json"
        rep = json.loads(s3.get_object(Bucket=BUCKET, Key=key)["Body"].read())
        if display_id:
            rep["display_id"] = display_id
        else:
            rep.pop("display_id", None)
        s3.put_object(Bucket=BUCKET, Key=key, Body=json.dumps(rep).encode(), ContentType="application/json")

    def fleet_report(self, *args):
        """Runs bedrock-fleet report against the seeded bucket with `args`. Returns the exit code and
        the output (stdout and stderr), so a test can hold the CLI to what the web app shows."""
        env = {k: v for k, v in os.environ.items() if not k.startswith(("AWS_", "BEDROCK_FLEET_"))}
        env.update({"AWS_ENDPOINT_URL": self.fleet.endpoint, "AWS_ACCESS_KEY_ID": "test",
                    "AWS_SECRET_ACCESS_KEY": "test", "AWS_REGION": REGION, "AWS_CONFIG_FILE": "/dev/null",
                    "AWS_SHARED_CREDENTIALS_FILE": "/dev/null", "AWS_EC2_METADATA_DISABLED": "true",
                    "HOME": str(self.fleet.work)})
        r = subprocess.run([str(BIN / "bedrock-fleet"), "report", "--bucket", BUCKET, "--region", REGION, *args],
                           env=env, capture_output=True, text=True, timeout=60)
        return r.returncode, r.stdout + r.stderr

    def sign_in_with_aws(self, session, app, key, path=""):
        """Signs in on instance `app` as the fake STS's access key `key` the way a person does:
        bedrock-fleet web login --no-browser prints a link, which a new browser session (`session`)
        opens. Then opens path, if given. Returns the CLI's output and the status of the page."""
        code, out = self.web_login(app, key)
        if code != 0:
            raise AssertionError(f"web login failed ({code}): {out}")
        m = re.search(r"https?://\S+/login/aws\?code=\S+", out)
        if not m:
            raise AssertionError("no sign-in link in: " + out)
        self.errors = []
        self._open_session(session, app)
        r = self.page.goto(m.group())
        self.page.wait_for_load_state("load")
        status = r.status if r else 0
        if path:
            status = self.go_to(path)
        return out, status

    def write_setup_config(self, name, account, setup_id, region="us-west-2", product="ide"):
        """Writes a minimal bedrock.yaml in the work directory and returns its path."""
        p = self.fleet.work / f"{name}.yaml"
        p.write_text(f'account: "{account}"\nregion: {region}\nid: {setup_id}\nproduct: {product}\n')
        return str(p)

    def sign_in_with_cli(self, session, app, key, cli, *args):
        """Signs in on instance `app` as `key` using an explicit CLI binary (`cli`) and extra args."""
        code, out = self.web_login(app, key, *args, cli=cli)
        if code != 0:
            raise AssertionError(f"{cli} web login failed ({code}): {out}")
        m = re.search(r"https?://\S+/login/aws\?code=\S+", out)
        if not m:
            raise AssertionError("no sign-in link in: " + out)
        self.errors = []
        self._open_session(session, app)
        r = self.page.goto(m.group())
        self.page.wait_for_load_state("load")
        return out, (r.status if r else 0)

    def legacy_aws_sign_in(self, session, app, key):
        """Signs in on instance `app` as `key` by posting a signed GetCallerIdentity request with NO
        `view` field, simulating an older CLI."""
        import secrets
        from botocore.auth import SigV4Auth
        from botocore.awsrequest import AWSRequest
        from botocore.credentials import Credentials

        origin = self.fleet.apps[app][2]
        sts_url = f"https://sts.{REGION}.amazonaws.com/"
        body = "Action=GetCallerIdentity&Version=2011-06-15"
        headers = {
            "Content-Type": "application/x-www-form-urlencoded; charset=utf-8",
            "X-Bedrock-Fleet-Server": origin,
            "X-Bedrock-Fleet-Nonce": secrets.token_hex(16),
        }
        req = AWSRequest(method="POST", url=sts_url, data=body, headers=headers)
        SigV4Auth(Credentials(key, "fake-secret"), "sts", REGION).add_auth(req)
        payload = json.dumps({
            "method": "POST",
            "url": sts_url,
            "headers": {k: [v] for k, v in req.headers.items()},
            "body": body,
        }).encode()
        http_req = urllib.request.Request(origin + "/api/login/aws", data=payload,
                                          headers={"Content-Type": "application/json"}, method="POST")
        with urllib.request.urlopen(http_req, timeout=10) as resp:
            data = json.loads(resp.read().decode())
        self.errors = []
        self._open_session(session, app)
        r = self.page.goto(data["url"])
        self.page.wait_for_load_state("load")
        return data, (r.status if r else 0)

    def open_app_page(self, app, path="/"):
        """Opens an unauthenticated page on app in a clean browser context."""
        self.errors = []
        self._open_session(f"anon-{app}", app)
        r = self.page.goto(self.base + path)
        self.page.wait_for_load_state("load")
        return r.status if r else 0

    def open_link_again(self, link):
        """Opens link in the current session; returns the status."""
        r = self.page.goto(link)
        self.page.wait_for_load_state("load")
        return r.status if r else 0

    def sign_out(self):
        """Clicks Sign out (in the account menu) and waits for the app's /signed-out page."""
        self.page.locator(".acct summary").click()
        self.page.locator('form[action="/logout"] button').first.click()
        self.page.wait_for_url(lambda u: u.startswith(self.base + "/signed-out"))
        self.page.wait_for_load_state("load")

    def current_session(self):
        return next(n for n, s in self.sessions.items() if s["page"] is self.page)

    def go_to(self, path):
        r = self.page.goto(self.base + path)
        self.page.wait_for_load_state("load")
        return r.status if r else 0

    def reload_page(self):
        self.page.reload()
        self.page.wait_for_load_state("load")

    def current_path(self):
        """The current URL without the base: path and query."""
        if not self.page.url.startswith(self.base + "/"):
            raise AssertionError(f"not on the app ({self.base}): {self.page.url}")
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

    def press_key(self, key):
        """Presses a key (Playwright's name, e.g. Escape) on whatever has the focus."""
        self.page.keyboard.press(key)

    def press_key_and_wait_for_navigation(self, key):
        """Presses a key on whatever has the focus and waits for the page it opens."""
        with self.page.expect_navigation():
            self.page.keyboard.press(key)
        self.page.wait_for_load_state("load")

    def wait_until_visible(self, selector, timeout=10):
        """Waits until the first element matching selector is visible."""
        self.page.locator(selector).first.wait_for(state="visible", timeout=float(timeout) * 1000)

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

    def table_column(self, header, table="table#t0"):
        """The cell texts under the header that starts with the given text, top to bottom."""
        return self.page.locator(table).first.evaluate("""(t, h) => {
            const i = [...t.tHead.rows[0].cells].findIndex(c => c.innerText.trim().startsWith(h));
            if (i < 0) throw new Error('no column ' + h);
            return [...t.tBodies[0].rows].filter(r => r.cells.length > i).map(r => r.cells[i].innerText.trim());
        }""", header)

    def numbers_should_be_sorted(self, values, direction="desc"):
        """Checks money/number texts are in order; '-' and '—' (no value) must come last."""
        def num(v):
            m = re.search(r"-?[\d,]+(?:\.\d+)?", v.replace("$", ""))
            return None if v in ("", "-", "—") or not m else float(m.group().replace(",", ""))
        nums = [num(v) for v in values]
        have = [n for n in nums if n is not None]
        if nums[:len(have)] != have:
            raise AssertionError(f"missing values are not last: {values}")
        if have != sorted(have, reverse=direction == "desc"):
            raise AssertionError(f"not sorted {direction}: {values}")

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

    def axis_labels_should_not_overlap(self, chart="trend"):
        """The month names under a chart's bars don't touch, and the last bar (the month shown) has
        its name. Returns the labels drawn."""
        got = self.page.evaluate("""(chart) => {
          const plot = document.querySelector(`[data-chart=${chart}] .plot`), box = plot.getBoundingClientRect();
          const ls = [...plot.querySelectorAll('svg text')].filter(t => /^[A-Z][a-z]{2}( \\d\\d)?$/.test(t.textContent))
            .map(t => { const r = t.getBoundingClientRect(); return { text: t.textContent, left: r.left, right: r.right }; })
            .sort((a, b) => a.left - b.left);
          const bars = JSON.parse(document.getElementById(plot.parentNode.dataset.src).textContent).trend.length;
          return { labels: ls, width: box.width, bars };
        }""", chart)
        ls = got["labels"]
        if not ls:
            raise AssertionError(f"no month labels on the {chart} chart")
        for a, b in zip(ls, ls[1:]):
            if a["right"] + 2 > b["left"]:
                raise AssertionError(f"{a['text']} and {b['text']} overlap on the {chart} chart "
                                     f"({got['width']:.0f} px wide, {got['bars']} bars)")
        return [l["text"] for l in ls]

    def filter_controls_should_line_up(self):
        """Every visible filter control (input, select, checkbox row, button) has the same height and
        bottom edge as the others in its row, within 1px. Returns the number of controls checked."""
        boxes = self.page.evaluate("""() => [...document.querySelectorAll('form.filters > *')]
          .filter(e => e.checkVisibility())
          .map(e => { const c = e.matches('label:not(.check), .field') ? e.querySelector('input,select') : e;
                      const r = c.getBoundingClientRect();
                      return {name: (e.textContent || c.name || '').trim().split('\\n')[0].slice(0, 20),
                              top: r.top, bottom: r.bottom, height: r.height}; })""")
        if not boxes:
            raise AssertionError("no filter controls on " + self.page.url)
        rows = {}
        for b in boxes:  # controls that wrapped onto another line form their own row
            rows.setdefault(round(b["bottom"] / 8), []).append(b)
        bad = []
        for row in rows.values():
            h, bottom = row[0]["height"], row[0]["bottom"]
            bad += [b for b in row if abs(b["height"] - h) > 1 or abs(b["bottom"] - bottom) > 1]
        if bad:
            raise AssertionError(f"misaligned filter controls on {self.page.url}: {boxes}")
        return len(boxes)

    def notices_should_be_shared(self):
        """The page's notes all use the one notice component, right under the title bar and its
        filters: no footnote lists or hint paragraphs, a role and an icon on each. Returns the
        notice kinds."""
        r = self.page.evaluate("""() => {
          const main = document.querySelector('main'), bad = [];
          main.querySelectorAll('.notes, p.hint').forEach(e => bad.push('footnote: ' + e.textContent.trim().slice(0, 60)));
          const kinds = [];
          main.querySelectorAll('.notice').forEach(n => {
            const kind = ['info', 'warn', 'error'].find(k => n.classList.contains(k));
            kinds.push(kind);
            if (!n.parentElement.matches('.notices')) bad.push('notice outside .notices');
            if (n.getAttribute('role') !== (kind === 'error' ? 'alert' : 'status')) bad.push('role of ' + kind);
            if (!n.querySelector(':scope > svg.ico')) bad.push('no icon');
          });
          const box = main.querySelector('.notices');
          if (box) {
            const prev = box.previousElementSibling;
            if (!prev || !prev.matches('.titlebar')) bad.push('notices not right after the title bar');
          }
          return {bad, kinds};
        }""")
        if r["bad"]:
            raise AssertionError(f"{self.page.url}: {r['bad']}")
        return r["kinds"]

    def set_viewport_size(self, width, height):
        """Resizes the window, to check a layout at another width."""
        self.page.set_viewport_size({"width": int(width), "height": int(height)})

    def column_help(self, header, table="table"):
        """Focuses the info button in the header that starts with the given text and returns its
        tooltip's text, failing unless the tooltip shows in the window and describes the button."""
        th = self.page.locator(f"{table} th").filter(has_text=header).first
        tip = th.locator("button.tip")
        tip.focus()
        text = self.page.locator("#" + tip.get_attribute("aria-describedby"))
        text.wait_for(state="visible")
        box, win = text.bounding_box(), self.page.viewport_size
        if box["x"] < 0 or box["y"] < 0 or box["x"] + box["width"] > win["width"] + 1 or box["y"] + box["height"] > win["height"] + 1:
            raise AssertionError(f"the {header} tooltip is outside the window: {box}")
        hit = self.page.evaluate("([x, y]) => document.elementFromPoint(x, y)?.closest('.tiptext') !== null",
                                 [box["x"] + box["width"] / 2, box["y"] + box["height"] / 2])
        if not hit:
            raise AssertionError(f"the {header} tooltip is covered or clipped")
        out = text.inner_text().strip()
        tip.blur()
        return out

    def visible_logos(self):
        """The file names of the visible logo images, failing if one did not load, plus the favicon's."""
        found = self.page.evaluate("""() => ({
          logos: [...document.querySelectorAll('.logo img')].filter(e => e.checkVisibility())
                   .map(e => ({src: e.src.split('/').pop().split('?')[0], ok: e.complete && e.naturalWidth > 0, alt: e.alt})),
          icon: (document.querySelector('link[rel=icon]') || {}).href || ''})""")
        bad = [lg for lg in found["logos"] if not lg["ok"] or lg["alt"] != "SUSE"]
        if bad:
            raise AssertionError(f"logo not loaded or without alt text on {self.page.url}: {bad}")
        return [lg["src"] for lg in found["logos"]] + [found["icon"].split("/").pop().split("?")[0]]

    def buttons_should_be_readable(self, minimum=4.5):
        """Every visible button and button-styled link has a text/background contrast ratio of at
        least `minimum` (WCAG AA). The background is the first opaque one up the tree. Running
        transitions (a theme switch fades colours) finish first, so a mid-fade colour isn't measured."""
        self.page.evaluate("() => Promise.all(document.getAnimations().map(a => a.finished))")
        found = self.page.evaluate("""() => {
          const rgb = s => (s.match(/[\\d.]+/g) || []).map(Number);
          const lum = ([r, g, b]) => [r, g, b].map(v => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; })
                                              .reduce((a, v, i) => a + v * [0.2126, 0.7152, 0.0722][i], 0);
          const bg = e => { for (; e; e = e.parentElement) { const c = rgb(getComputedStyle(e).backgroundColor);
                              if (c.length === 3 || c[3] > 0) return c.slice(0, 3); } return [255, 255, 255]; };
          return [...document.querySelectorAll('button, .btn')].filter(e => e.checkVisibility() && e.textContent.trim())
            .map(e => { const a = lum(rgb(getComputedStyle(e).color)), b = lum(bg(e));
                        return {text: e.textContent.trim().slice(0, 20), ratio: (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)}; });
        }""")
        bad = [f"{b['text']!r} {b['ratio']:.2f}" for b in found if b["ratio"] < float(minimum)]
        if bad:
            raise AssertionError(f"buttons below {minimum}:1 contrast on {self.page.url}: {', '.join(bad)}")
        return len(found)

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

    def fetch_csv(self, query=None):
        """Fetches the current page with `format=csv` (or extra query text) as the signed-in user; returns the CSV text."""
        from urllib.parse import urlsplit, parse_qsl, urlencode, urlunsplit
        u = urlsplit(self.page.url)
        q = [kv for kv in parse_qsl(u.query, keep_blank_values=True) if kv[0] != "format"]
        q.append(("format", "csv"))
        url = urlunsplit((u.scheme, u.netloc, u.path, urlencode(q), ""))
        r = self.page.request.get(url)
        if not r.ok:
            raise AssertionError(f"GET {url}: {r.status}")
        if "text/csv" not in r.headers.get("content-type", ""):
            raise AssertionError(f"GET {url}: content type {r.headers.get('content-type')}")
        return r.text()

    def fetch_json(self, path):
        """GETs `path` as the signed-in user and returns the parsed JSON."""
        from urllib.parse import urljoin
        r = self.page.request.get(urljoin(self.page.url, path))
        if not r.ok:
            raise AssertionError(f"GET {path}: {r.status}")
        return r.json()

    def csv_value(self, text, key, column="SPEND (USD)"):
        """The `column` cell of the CSV row whose first cell is `key`, as a number."""
        import csv
        import io
        rows = list(csv.DictReader(io.StringIO(text)))
        for r in rows:
            if next(iter(r.values())) == key:
                return float(r[column])
        raise AssertionError(f"no row {key!r} in:\n{text}")

    def csv_sum(self, text, column="SPEND (USD)"):
        """The sum of a CSV column."""
        import csv
        import io
        return round(sum(float(r[column] or 0) for r in csv.DictReader(io.StringIO(text))), 2)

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
    """Instances on the seeded data: a global admin, a platform-team group admin, and two Bedrock
    users of the dev setup (My usage), one active and one paused.

    The dev sign-in listens on 127.0.0.1 only, so in a container (PREVIEW_FORWARD=1) each app listens
    on port+10000 and the port is forwarded to it from 0.0.0.0; run.sh publishes the ports on the
    host's 127.0.0.1 only. Each app's session cookie is named after its port, so the instances
    don't sign each other out in one browser.
    """
    forward = os.environ.get("PREVIEW_FORWARD") == "1"
    apps = [("global", DEV_ROLES["global"], int(os.environ.get("PREVIEW_PORT", "8088")), "127.0.0.1"),
            ("group", DEV_ROLES["group"], int(os.environ.get("PREVIEW_GROUP_PORT", "8089")), "localhost"),
            ("user", DEV_ROLES["user"], int(os.environ.get("PREVIEW_USER_PORT", "8090")), "127.0.0.1"),
            ("paused", DEV_ROLES["paused"], int(os.environ.get("PREVIEW_PAUSED_PORT", "8091")), "127.0.0.1")]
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
        print(f"Bedrock user (dev-user02):   http://127.0.0.1:{apps[2][2]}/me")
        print(f"Paused user (dev-user01):    http://127.0.0.1:{apps[3][2]}/me")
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
