// Command bedrock-fleet-web serves the fleet report on the web: the views of bedrock-fleet report
// for global and group admins, signed in with their AWS identity, from a database the report bucket feeds.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdsauth "github.com/aws/aws-sdk-go-v2/feature/rds/auth"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/auth"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/config"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/ingest"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/web"
	"github.com/SUSE/bedrock-toolkit/internal/weblogin"
)

var version = "dev"

const usageText = `Usage: bedrock-fleet-web [command]

Commands:
  serve     serve the app (the default); configured by BEDROCK_FLEET_* variables
  policy    print the least-privilege IAM policy of the app's identity
  db setup-iam [--user fleet_app]
            as the database's admin, create the tables and the user the app signs in as with
            RDS IAM authentication (BEDROCK_FLEET_DATABASE_IAM_AUTH)
  version   print the version

See fleet-web-guide.md for the settings.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Getenv)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bedrock-fleet-web:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, getenv func(string) string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		if len(args) > 0 {
			return errors.New("serve takes no arguments: set BEDROCK_FLEET_* variables")
		}
		return serve(ctx, getenv)
	case "policy":
		return printPolicy(args, out)
	case "db":
		return setupDB(ctx, args, out, getenv)
	case "version":
		_, err := fmt.Fprintln(out, version)
		return err
	case "help", "-h", "--help":
		_, err := fmt.Fprint(out, usageText)
		return err
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usageText)
}

// policyDoc is the app identity's IAM policy: read the bucket, and with events, consume its queue.
func policyDoc(bucket, region, account string, events bool, dbResource, dbUser string) map[string]any {
	stmts := []map[string]any{
		{"Sid": "ListReportBucket", "Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::" + bucket},
		{"Sid": "ReadReports", "Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::" + bucket + "/*"},
	}
	if events {
		stmts = append(stmts,
			map[string]any{"Sid": "ConsumeReportEvents", "Effect": "Allow",
				"Action":   []string{"sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ListQueueTags"},
				"Resource": fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, account, fleet.EventsQueueName(bucket))},
			// ListQueues can't be limited to a queue; it finds the queue that fleet init --events tagged.
			map[string]any{"Sid": "FindReportEventsQueue", "Effect": "Allow", "Action": "sqs:ListQueues", "Resource": "*"})
	}
	if dbResource != "" {
		stmts = append(stmts, map[string]any{"Sid": "ConnectToDatabase", "Effect": "Allow", "Action": "rds-db:connect",
			"Resource": fmt.Sprintf("arn:aws:rds-db:%s:%s:dbuser:%s/%s", region, account, dbResource, dbUser)})
	}
	return map[string]any{"Version": "2012-10-17", "Statement": stmts}
}

func printPolicy(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("policy", flag.ContinueOnError)
	bucket := fs.String("bucket", "", "the central report bucket (required)")
	region := fs.String("region", "", "the bucket's region (required with --events)")
	account := fs.String("account", "", "the bucket's account (required with --events)")
	events := fs.Bool("events", true, "allow the bucket's event queue (fleet init --events)")
	dbResource := fs.String("db-resource-id", "", "with IAM database authentication: the database's resource ID (db-… or cluster-…)")
	dbUser := fs.String("db-user", "fleet_app", "with --db-resource-id: the database user")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbResource != "" && (*region == "" || *account == "") {
		return errors.New("policy: --region and --account are required with --db-resource-id")
	}
	if *bucket == "" {
		return errors.New("policy: --bucket is required")
	}
	if *events && (*region == "" || *account == "") {
		return errors.New("policy: --region and --account are required for the event queue, or use --events=false")
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(policyDoc(*bucket, *region, *account, *events, *dbResource, *dbUser))
}

var rdsHostRE = regexp.MustCompile(`\.([a-z]{2}(?:-[a-z]+)+-\d)\.rds\.amazonaws\.com(?:\.cn)?$`)

// iamToken makes RDS IAM authentication tokens, signed with the app's credentials, in the
// database's region (from its RDS host name, else the app's).
func iamToken(awsCfg aws.Config) store.PasswordFunc {
	return func(ctx context.Context, host string, port uint16, user string) (string, error) {
		region := awsCfg.Region
		if m := rdsHostRE.FindStringSubmatch(host); m != nil {
			region = m[1]
		}
		return rdsauth.BuildAuthToken(ctx, net.JoinHostPort(host, strconv.Itoa(int(port))), region, user, awsCfg.Credentials)
	}
}

// setupDB runs db setup-iam: as the database's admin user (BEDROCK_FLEET_DATABASE_URL and
// BEDROCK_FLEET_DATABASE_PASSWORD), make the tables and the IAM user the app signs in as.
func setupDB(ctx context.Context, args []string, out io.Writer, getenv func(string) string) error {
	if len(args) == 0 || args[0] != "setup-iam" {
		return errors.New("usage: bedrock-fleet-web db setup-iam [--user fleet_app]")
	}
	fs := flag.NewFlagSet("db setup-iam", flag.ContinueOnError)
	user := fs.String("user", "fleet_app", "the database user the app signs in as with IAM")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	raw := getenv("BEDROCK_FLEET_DATABASE_URL")
	pw := getenv("BEDROCK_FLEET_DATABASE_PASSWORD")
	if f := getenv("BEDROCK_FLEET_DATABASE_PASSWORD_FILE"); pw == "" && f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		pw = strings.TrimSpace(string(b))
	}
	if !strings.HasPrefix(raw, "postgres://") && !strings.HasPrefix(raw, "postgresql://") {
		return errors.New("db setup-iam: set BEDROCK_FLEET_DATABASE_URL to the database, as its admin user (postgres://ADMIN@HOST:5432/DB?sslmode=require)")
	}
	raw, err := store.WithPassword(raw, pw)
	if err != nil {
		return err
	}
	st, err := store.Open(raw)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("creating the tables: %w", err)
	}
	if err := st.SetupIAMUser(ctx, *user); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Database user %s signs in with IAM and owns the app's tables. Give the app rds-db:connect on it (bedrock-fleet-web policy --db-resource-id).\n", *user)
	return err
}

func serve(ctx context.Context, getenv func(string) string) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	awsCfg, err := awsx.Load(ctx, "", cfg.Region)
	if err != nil {
		return fmt.Errorf("loading AWS credentials: %w", err)
	}
	if awsCfg.Region == "" {
		return errors.New("no AWS region: set BEDROCK_FLEET_REGION to the bucket's region")
	}
	var st *store.Store
	if cfg.DatabaseIAMAuth {
		st, err = store.OpenPostgres(cfg.DatabaseURL, iamToken(awsCfg))
		log.Info("database: IAM authentication")
	} else {
		dbURL := cfg.DatabaseURL
		if dbURL, err = store.WithPassword(dbURL, cfg.DatabasePassword); err != nil {
			return err
		}
		st, err = store.Open(dbURL)
	}
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if err := migrate(ctx, st, log); err != nil {
		return err
	}
	s3c := s3.NewFromConfig(awsCfg, awsx.QuietS3)
	sqsc := sqs.NewFromConfig(awsCfg, func(o *sqs.Options) {
		if r := queueRegion(cfg.QueueURL); r != "" {
			o.Region = r
		}
	})

	clock, err := fleet.EnvClock(os.Getenv)
	if err != nil {
		return err
	}
	if clock != nil {
		log.Warn("test clock: the reports are read as of a set time, not now", "env", fleet.NowEnv, "now", clock().UTC().Format(time.RFC3339))
	}
	loader := &data.Loader{Store: st, Log: log, Now: clock}
	in := &ingest.Ingester{S3: s3c, Bucket: cfg.Bucket, Store: st, OnChange: loader.Kick}
	ctl := &ingest.Controller{In: in, SQS: sqsc, QueueURL: cfg.QueueURL, Discover: *cfg.DiscoverQueue,
		PullInterval: cfg.PullInterval, ResyncInterval: cfg.ResyncInterval, Log: log}

	authz := func(c fleet.Caller, view weblogin.View) (string, string) {
		snap := loader.Current()
		if snap == nil {
			return "", ""
		}
		a := data.Resolve(c, cfg.GlobalRoles, snap.Groups, snap.Accounts, snap.Reports, snap.DefaultAccountRoles)
		if !a.Any() {
			return "", ""
		}
		a, deny := data.Narrow(a, c, snap.Groups, view)
		if !a.Any() {
			return "", deny
		}
		return a.Roles(), ""
	}
	au, err := auth.New(auth.Config{BaseURL: cfg.BaseURL, SessionSecret: []byte(cfg.SessionSecret), SessionTTL: cfg.SessionTTL,
		DevRole: cfg.DevRole, STS: &auth.Verifier{Regions: cfg.STSRegions, Endpoint: cfg.STSEndpoint, Nonces: st}, Tickets: st,
		Authorize: authz, Log: log, TrustedProxies: cfg.Proxies,
		Audit: func(ctx context.Context, e store.AuditEvent) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := st.Audit(ctx, e); err != nil {
				log.Error("audit log", "event", e.Event, "subject", e.Subject, "error", err)
			}
		}})
	if err != nil {
		return err
	}
	if au.Dev() {
		log.Warn("dev sign-in: no AWS sign-in; anyone who can reach the app is signed in", "role", cfg.DevRole)
	}
	if cfg.STSEndpoint != "" {
		log.Warn("sign-in requests go to a test STS endpoint, not AWS", "endpoint", cfg.STSEndpoint)
	}
	srv := &web.Server{Auth: au, Data: loader, Ingest: ctl, Store: st, GlobalRoles: cfg.GlobalRoles, AccountNames: cfg.AccountNames, Version: version, Log: log,
		AuditRetention: cfg.AuditRetention, Now: clock}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { loader.Run(ctx) })
	wg.Go(func() { ctl.Run(ctx) })
	wg.Go(func() { au.Run(ctx) })
	if cfg.AuditRetention > 0 {
		log.Info("sign-ins are pruned", "retention", cfg.AuditRetentionSpec)
		wg.Go(func() { pruneAudit(ctx, st, cfg.AuditRetention, time.Hour, log) })
	} else {
		log.Info("sign-ins are kept forever")
	}

	hs := &http.Server{Addr: cfg.Listen, Handler: limit(srv.Handler(), 256), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("serving", "listen", cfg.Listen, "base_url", cfg.BaseURL, "bucket", cfg.Bucket, "version", version)
	select {
	case err = <-errc:
	case <-ctx.Done():
		log.Info("shutting down")
		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		err = hs.Shutdown(sctx)
		scancel()
	}
	cancel()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// pruneAudit deletes sign-in events older than retention, now and then every interval, in
// batches so that a big prune never holds the table long. Every replica may run it: deleting
// what another replica deleted is a no-op.
func pruneAudit(ctx context.Context, st interface {
	PruneAudit(ctx context.Context, before time.Time, batch int) (int64, error)
}, retention, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := st.PruneAudit(ctx, time.Now().Add(-retention), 1000)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Error("audit prune", "deleted", n, "error", err)
		case n > 0:
			log.Info("audit pruned", "deleted", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// migrate updates the schema, retrying while the database comes up.
func migrate(ctx context.Context, st *store.Store, log *slog.Logger) error {
	delay := time.Second
	for {
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := st.Migrate(mctx)
		cancel()
		if err == nil {
			return nil
		}
		if delay > 30*time.Second {
			return fmt.Errorf("database: %w", err)
		}
		log.Warn("database not ready", "error", err, "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// limit answers 503 beyond n requests at once, rather than queueing without bound.
func limit(h http.Handler, n int) http.Handler {
	sem := make(chan struct{}, n)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			h.ServeHTTP(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusServiceUnavailable)
		}
	})
}

// queueRegion is the region in an SQS queue URL (https://sqs.<region>.amazonaws.com/…).
func queueRegion(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	parts := strings.Split(u.Hostname(), ".")
	if len(parts) >= 3 && parts[0] == "sqs" {
		return parts[1]
	}
	return ""
}
