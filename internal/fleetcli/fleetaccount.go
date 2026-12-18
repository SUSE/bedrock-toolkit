package fleetcli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/plan"
)

func (a *App) fleetAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "account",
		Short: "Account admins: who sees one account's (or one setup's) setups and users in the web app",
		Long: `An account admin sees, in the fleet web app, the setups of one account and their users' spend,
limits and status, and nothing else. Use it for the admin of a team's own account; a fleet group
is for an admin of several accounts or setups. An account can have several setups (IDs): grant
<account-id> for all of them, including later ones, or <account-id>/<id> for one.

The central admin (the profile of the report bucket's account) manages them:

  bedrock-fleet account set <target>      map IAM roles to the account or setup, or change them
  bedrock-fleet account default           default IAM role patterns for reporting accounts without a mapping
  bedrock-fleet account list              the bucket's account admins and defaults
  bedrock-fleet account remove <target>   stop the account's (or setup's) admins seeing it

The mapping is one file per account in the bucket, _accounts/<account-id>.json, that the web app
reads, plus optional default role patterns in _accounts/_default.json. It has no access point: in
the CLI, an account's admin runs bedrock-admin usage in the account itself.`,
	}
	cmd.AddCommand(a.fleetAccountSetCmd(), a.fleetAccountDefaultCmd(), a.fleetAccountListCmd(), a.fleetAccountRemoveCmd())
	return cmd
}

// cloneAccount deep-copies an account's mapping (nil: a new one for account).
func cloneAccount(old *fleet.AccountAdmin, account string) fleet.AccountAdmin {
	if old == nil {
		return fleet.AccountAdmin{Schema: 1, Account: account}
	}
	want := *old
	want.Roles = slices.Clone(old.Roles)
	want.Setups = map[string]fleet.SetupAdmins{}
	for id, s := range old.Setups {
		want.Setups[id] = fleet.SetupAdmins{Roles: slices.Clone(s.Roles)}
	}
	return want
}

// editAccount applies set's changes to old (nil: none yet): to the account-wide roles when id
// is "", else to the setup id's. name is nil when not given.
func editAccount(old *fleet.AccountAdmin, account, id string, name *string, add, remove []string) (fleet.AccountAdmin, error) {
	want := cloneAccount(old, account)
	target := account
	if id != "" {
		target += "/" + id
	}
	if name != nil {
		want.Name = *name
	}
	groups := want.Roles
	if id != "" {
		groups = want.Setups[id].Roles
	}
	var missing []string
	for _, r := range remove {
		if !slices.Contains(groups, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return want, fmt.Errorf("%s has no role %s", target, strings.Join(missing, ", "))
	}
	groups = slices.DeleteFunc(append(groups, add...), func(g string) bool { return slices.Contains(remove, g) })
	if id == "" {
		want.Roles = groups
	} else {
		if want.Setups == nil {
			want.Setups = map[string]fleet.SetupAdmins{}
		}
		want.Setups[id] = fleet.SetupAdmins{Roles: groups}
	}
	want.Normalize()
	if len(want.AllRoles()) == 0 {
		if old == nil {
			return want, fmt.Errorf("pass --role: %s has no admins yet", target)
		}
		return want, fmt.Errorf("that leaves account %s without roles: remove it with bedrock-fleet account remove %s", account, account)
	}
	return want, want.Check()
}

// removeAccountTarget is remove's change: no file (nil) for an account, or old without the setup.
func removeAccountTarget(old *fleet.AccountAdmin, account, id string) (*fleet.AccountAdmin, error) {
	if id == "" {
		return nil, nil
	}
	if _, ok := old.Setups[id]; !ok {
		return nil, fmt.Errorf("setup %s/%s has no admins of its own", account, id)
	}
	want := cloneAccount(old, account)
	delete(want.Setups, id)
	want.Normalize()
	if len(want.AllRoles()) == 0 {
		return nil, nil
	}
	return &want, nil
}

// accountDiff lists what changes from old to want.
func accountDiff(old, want *fleet.AccountAdmin) []string {
	var out []string
	if old.Name != want.Name {
		if want.Name == "" {
			out = append(out, "name: remove "+old.Name)
		} else {
			out = append(out, "name: "+want.Name)
		}
	}
	diff := func(what string, o, w []string) {
		for _, g := range w {
			if !slices.Contains(o, g) {
				out = append(out, what+": add "+g)
			}
		}
		for _, g := range o {
			if !slices.Contains(w, g) {
				out = append(out, what+": remove "+g)
			}
		}
	}
	diff("roles", old.Roles, want.Roles)
	ids := append(old.SetupIDs(), want.SetupIDs()...)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		diff("setup "+id+" roles", old.Setups[id].Roles, want.Setups[id].Roles)
	}
	return out
}

// accountItems is the plan that makes the account's file match want (nil: delete it), given its
// current file (nil: none).
func accountItems(store groupStore, bucket, id string, old, want *fleet.AccountAdmin, now func() time.Time) []*plan.Item {
	target := "account admins s3://" + bucket + "/" + fleet.AccountKey(id)
	it := &plan.Item{Section: "accounts", Target: target, Op: plan.OK}
	switch {
	case want == nil && old == nil:
		return nil
	case want == nil:
		it.Op, it.Details = plan.Delete, []string{"delete"}
		it.Apply = func(ctx context.Context) error {
			if _, err := store.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(fleet.AccountKey(id))}); err != nil {
				return fmt.Errorf("deleting %s: %w", target, err)
			}
			return nil
		}
		return []*plan.Item{it}
	case old == nil:
		it.Op, it.Details = plan.Create, accountDiff(&fleet.AccountAdmin{}, want)
	case len(accountDiff(old, want)) > 0:
		it.Op, it.Details = plan.Update, accountDiff(old, want)
	}
	if it.Op.Pending() {
		w := *want
		it.Apply = func(ctx context.Context) error {
			w.Schema, w.UpdatedAt = 1, now().UTC()
			return fleet.PutAccountAdmin(ctx, store, bucket, w)
		}
	}
	return []*plan.Item{it}
}

// readAccountIfAny reads an account's mapping; nil when there is none.
func readAccountIfAny(ctx context.Context, r fleet.Reader, bucket, id string) (*fleet.AccountAdmin, error) {
	m, err := fleet.ReadAccountAdmin(ctx, r, bucket, id)
	if awsx.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading account %s: %w", id, err)
	}
	return &m, nil
}

// readAccountDefaultsIfAny reads the default account-admin role patterns; nil when there is none.
func readAccountDefaultsIfAny(ctx context.Context, r fleet.Reader, bucket string) (*fleet.AccountDefaults, error) {
	d, err := fleet.ReadAccountDefaults(ctx, r, bucket)
	if awsx.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := d.Check(); err != nil {
		return nil, err
	}
	d.Normalize()
	return &d, nil
}

// editAccountDefaults applies default's changes to old (nil: none yet). Returning (nil, nil) means
// delete the defaults file.
func editAccountDefaults(old *fleet.AccountDefaults, add, remove []string) (*fleet.AccountDefaults, error) {
	var cur []string
	if old != nil {
		cur = slices.Clone(old.Roles)
	}
	var missing []string
	for _, r := range remove {
		if !slices.Contains(cur, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("default account roles have no role %s", strings.Join(missing, ", "))
	}
	roles := slices.DeleteFunc(append(cur, add...), func(g string) bool { return slices.Contains(remove, g) })
	want := fleet.AccountDefaults{Schema: 1, Roles: roles}
	want.Normalize()
	if len(want.Roles) == 0 {
		if old == nil {
			return nil, errors.New("pass --role: no default account roles are set yet")
		}
		return nil, nil
	}
	return &want, want.Check()
}

// accountDefaultsDiff lists what changes from old to want.
func accountDefaultsDiff(old, want *fleet.AccountDefaults) []string {
	var o, w []string
	if old != nil {
		o = old.Roles
	}
	if want != nil {
		w = want.Roles
	}
	var out []string
	for _, r := range w {
		if !slices.Contains(o, r) {
			out = append(out, "roles: add "+r)
		}
	}
	for _, r := range o {
		if !slices.Contains(w, r) {
			out = append(out, "roles: remove "+r)
		}
	}
	return out
}

// accountDefaultItems is the plan that makes _accounts/_default.json match want (nil: delete it).
func accountDefaultItems(store groupStore, bucket string, old, want *fleet.AccountDefaults, now func() time.Time) []*plan.Item {
	target := "default account admins s3://" + bucket + "/" + fleet.AccountDefaultsKey
	it := &plan.Item{Section: "accounts", Target: target, Op: plan.OK}
	switch {
	case want == nil && old == nil:
		return nil
	case want == nil:
		it.Op, it.Details = plan.Delete, []string{"delete"}
		it.Apply = func(ctx context.Context) error {
			return fleet.DeleteAccountDefaults(ctx, store, bucket)
		}
		return []*plan.Item{it}
	case old == nil:
		it.Op, it.Details = plan.Create, accountDefaultsDiff(nil, want)
	case len(accountDefaultsDiff(old, want)) > 0:
		it.Op, it.Details = plan.Update, accountDefaultsDiff(old, want)
	}
	if it.Op.Pending() {
		w := *want
		it.Apply = func(ctx context.Context) error {
			w.Schema, w.UpdatedAt = 1, now().UTC()
			return fleet.PutAccountDefaults(ctx, store, bucket, w)
		}
	}
	return []*plan.Item{it}
}

// FleetAccountDefaultsJSON is fleet account default --json (when showing current defaults).
type FleetAccountDefaultsJSON struct {
	Roles []string `json:"roles"`
}

func (a *App) fleetAccountDefaultCmd() *cobra.Command {
	var bucket, region string
	var add, remove []string
	var clear bool
	cmd := &cobra.Command{
		Use:   "default",
		Short: "Set or show default IAM role patterns for reporting accounts without an explicit mapping",
		Long: `fleet account default configures IAM role name patterns (such as AWSReservedSSO_AWSAdministratorAccess_*)
that automatically grant account-admin access in the fleet web app to any reporting account that
does not have an explicit per-account mapping (_accounts/<account-id>.json).

--role takes an IAM role name only (not an ARN; * matches any characters, bare * is not allowed).
Callers match only for their own account and only when that account reports to the fleet and has no
explicit account mapping. Run without flags to show the current default patterns.

It writes _accounts/_default.json to the report bucket; the web app picks it up at its next sync.
It asks before changing anything unless --yes is given; --dry-run only shows what it would do.`,
		Example: `  bedrock-fleet account default
  bedrock-fleet account default --role 'AWSReservedSSO_AWSAdministratorAccess_*' --role 'AWSReservedSSO_AdministratorAccess_*'
  bedrock-fleet account default --remove-role 'AWSReservedSSO_AdministratorAccess_*'
  bedrock-fleet account default --clear`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if clear && (len(add) > 0 || len(remove) > 0) {
				return errors.New("--clear can't be combined with --role or --remove-role")
			}
			for _, r := range append(slices.Clone(add), remove...) {
				if err := fleet.CheckDefaultRole(r); err != nil {
					return err
				}
			}
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			old, err := readAccountDefaultsIfAny(ctx, s3c, rb.Name)
			if err != nil {
				return fmt.Errorf("reading default account roles: %w", err)
			}
			if !clear && len(add) == 0 && len(remove) == 0 {
				var roles []string
				if old != nil {
					roles = old.Roles
				}
				if a.JSON {
					return a.writeJSON(FleetAccountDefaultsJSON{Roles: nonNil(roles)})
				}
				if len(roles) == 0 {
					a.Printf("No default account admin roles in s3://%s: add them with bedrock-fleet account default --role <pattern>.\n", rb.Name)
					return nil
				}
				a.Printf("Default account admin roles in s3://%s:\n", rb.Name)
				for _, r := range roles {
					a.Printf("  %s\n", r)
				}
				return nil
			}
			var want *fleet.AccountDefaults
			if !clear {
				want, err = editAccountDefaults(old, add, remove)
				if err != nil {
					return err
				}
			} else if old == nil {
				return fmt.Errorf("no default account admin roles in s3://%s", rb.Name)
			}
			p := &plan.Plan{Header: fmt.Sprintf("Default account admins in s3://%s (account %s)", rb.Name, c.Account),
				Items: accountDefaultItems(s3c, rb.Name, old, want, a.Now)}
			_, err = a.applyPlan(ctx, p, "fleet account default")
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	fl.StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	fl.StringSliceVar(&add, "role", nil, "IAM role name pattern (* allowed, bare * disallowed) granting account-admin access to unmapped reporting accounts; repeat for more")
	fl.StringSliceVar(&remove, "remove-role", nil, "default role pattern to remove; repeat for more")
	fl.BoolVar(&clear, "clear", false, "remove all default account-admin role patterns")
	return cmd
}

func (a *App) fleetAccountSetCmd() *cobra.Command {
	var bucket, region, name string
	var add, remove []string
	cmd := &cobra.Command{
		Use:   "set <account-id>[/<id>]",
		Short: "Map IAM roles to an account's or a setup's admins, or change them",
		Long: `fleet account set lets the callers of --role (an IAM role of that account, such as its IAM Identity
Center admin role) see, in the fleet web app, every setup of the account and their users, including
setups installed later; with <account-id>/<id>, only that setup (an account can host several).
--role is a role ARN whose name may hold * (any characters), an IAM user ARN or the account's root
ARN; repeat it for more. --remove-role takes one away from the same target, and --name sets the
name shown next to the account ID (--name "" removes it; the web app's account_names setting wins
over it). It grants only web app access, not S3 or CLI access.

It writes _accounts/<account-id>.json to the report bucket; the web app picks it up at its next
sync, and applies it to signed-in people at once. It asks before changing anything
unless --yes is given; --dry-run only shows what it would do.`,
		Example: `  bedrock-fleet account set 111122223333 --role 'arn:aws:iam::111122223333:role/AWSReservedSSO_AdministratorAccess_*' --name team-a
  bedrock-fleet account set 111122223333/dev --role arn:aws:iam::111122223333:role/dev-team
  bedrock-fleet account set 111122223333 --remove-role arn:aws:iam::111122223333:role/old-admins`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			account, setup, err := parseAccountTarget(args[0])
			if err != nil {
				return err
			}
			var np *string
			if cmd.Flags().Changed("name") {
				np = &name
			}
			if len(add)+len(remove) == 0 && np == nil {
				return errors.New("pass --role, --remove-role or --name")
			}
			for _, r := range append(slices.Clone(add), remove...) {
				if err := fleet.CheckAccountRole(account, r); err != nil {
					return err
				}
			}
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			old, err := readAccountIfAny(ctx, s3c, rb.Name, account)
			if err != nil {
				return err
			}
			want, err := editAccount(old, account, setup, np, add, remove)
			if err != nil {
				return err
			}
			p := &plan.Plan{Header: fmt.Sprintf("Account admins of %s in s3://%s (account %s)", account, rb.Name, c.Account),
				Items: accountItems(s3c, rb.Name, account, old, &want, a.Now)}
			_, err = a.applyPlan(ctx, p, "fleet account set")
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	fl.StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	fl.StringSliceVar(&add, "role", nil, "IAM role ARN of the account (* allowed in the name) whose callers may see the account (or the setup) in the web app; repeat for more")
	fl.StringSliceVar(&remove, "remove-role", nil, "role to take away; repeat for more")
	fl.StringVar(&name, "name", "", "name shown next to the account ID in the web app")
	return cmd
}

func (a *App) fleetAccountRemoveCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "remove <account-id>[/<id>]",
		Short: "Stop an account's (or a setup's) admins seeing it in the web app",
		Long: `fleet account remove deletes _accounts/<account-id>.json: none of the account's admins, account-wide
or per setup, see it in the web app any more (from its next sync, also for people already signed in). With <account-id>/<id>, it removes only that setup's own admins. The setups and
reports stay. It asks before changing anything unless --yes is given; --dry-run only shows what it
would do.`,
		Example: `  bedrock-fleet account remove 111122223333/dev
  bedrock-fleet account remove 111122223333`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			account, setup, err := parseAccountTarget(args[0])
			if err != nil {
				return err
			}
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			old, err := readAccountIfAny(ctx, s3c, rb.Name, account)
			if err != nil {
				return err
			}
			if old == nil {
				return fmt.Errorf("no account admins for %s in s3://%s", account, rb.Name)
			}
			want, err := removeAccountTarget(old, account, setup)
			if err != nil {
				return err
			}
			p := &plan.Plan{Header: fmt.Sprintf("Account admins of %s in s3://%s (account %s)", account, rb.Name, c.Account),
				Items: accountItems(s3c, rb.Name, account, old, want, a.Now)}
			_, err = a.applyPlan(ctx, p, "fleet account remove")
			return err
		},
	}
	cmd.Flags().StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	cmd.Flags().StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	return cmd
}

// FleetAccountsJSON is fleet account list --json.
type FleetAccountsJSON struct {
	DefaultRoles []string             `json:"default_roles,omitempty"`
	Accounts     []fleet.AccountAdmin `json:"accounts"`
	Problems     []string             `json:"problems,omitempty"`
}

func (a *App) fleetAccountListCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the account admins of the report bucket",
		Long: `fleet account list shows, for the central admin, any default account-admin role patterns and
each account with explicit admins: its name, the roles that see the whole account, and those that
see one setup (as <id>: <roles>).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			s3c := c.S3In(rb.Region)
			accounts, problems, err := fleet.ReadAccountAdmins(ctx, s3c, rb.Name)
			if err != nil {
				return err
			}
			var defaultRoles []string
			if defs, err := readAccountDefaultsIfAny(ctx, s3c, rb.Name); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", fleet.AccountDefaultsKey, err))
			} else if defs != nil {
				defaultRoles = defs.Roles
			}
			defer a.warnAll(problems)
			if a.JSON {
				return a.writeJSON(FleetAccountsJSON{DefaultRoles: defaultRoles, Accounts: nonNil(accounts), Problems: problems})
			}
			if len(defaultRoles) > 0 {
				a.Printf("Default account admin roles (reporting accounts without an explicit mapping): %s\n", strings.Join(defaultRoles, ", "))
				if len(accounts) > 0 {
					a.Printf("\n")
				}
			}
			if len(accounts) == 0 {
				if len(defaultRoles) == 0 {
					a.Printf("No account admins in s3://%s: add them with bedrock-fleet account set or bedrock-fleet account default.\n", rb.Name)
				}
				return nil
			}
			writeTabs(a, []string{"ACCOUNT", "NAME", "ROLES", "SETUPS"}, accountRows(accounts))
			return nil
		},
	}
	cmd.Flags().StringVar(&bucket, "bucket", "", "name of the central report bucket (default: the one fleet init tagged)")
	cmd.Flags().StringVar(&region, "region", "", "region of the bucket (default: the bucket's own)")
	return cmd
}

func accountRows(accounts []fleet.AccountAdmin) [][]string {
	rows := make([][]string, len(accounts))
	for i, m := range accounts {
		var setups []string
		for _, id := range m.SetupIDs() {
			setups = append(setups, id+": "+strings.Join(m.Setups[id].Roles, ", "))
		}
		rows[i] = []string{m.Account, m.Name, cmp.Or(strings.Join(m.Roles, ", "), "-"), cmp.Or(strings.Join(setups, "; "), "-")}
	}
	return rows
}

// parseAccountTarget parses <account-id> or <account-id>/<id>.
func parseAccountTarget(t string) (account, id string, err error) {
	if account, id, err = fleet.ParseMember(t); err != nil {
		return "", "", fmt.Errorf("%q: use a 12-digit account ID, or account/id for one setup", t)
	}
	return account, id, nil
}
