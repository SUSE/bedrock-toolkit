package admincli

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

  bedrock-admin fleet account set <target>      map IdP groups to the account or setup, or change them
  bedrock-admin fleet account list              the bucket's account admins
  bedrock-admin fleet account remove <target>   stop the account's (or setup's) admins seeing it

The mapping is one file per account in the bucket, _accounts/<account-id>.json, that the web app
reads. It has no access point: in the CLI, an account's admin runs bedrock-admin usage in the
account itself.`,
	}
	cmd.AddCommand(a.fleetAccountSetCmd(), a.fleetAccountListCmd(), a.fleetAccountRemoveCmd())
	return cmd
}

// cloneAccount deep-copies an account's mapping (nil: a new one for account).
func cloneAccount(old *fleet.AccountAdmin, account string) fleet.AccountAdmin {
	if old == nil {
		return fleet.AccountAdmin{Schema: 1, Account: account}
	}
	want := *old
	want.IdPGroups = slices.Clone(old.IdPGroups)
	want.Setups = map[string]fleet.SetupAdmins{}
	for id, s := range old.Setups {
		want.Setups[id] = fleet.SetupAdmins{IdPGroups: slices.Clone(s.IdPGroups)}
	}
	return want
}

// editAccount applies set's changes to old (nil: none yet): to the account-wide IdP groups when id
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
	groups := want.IdPGroups
	if id != "" {
		groups = want.Setups[id].IdPGroups
	}
	var missing []string
	for _, r := range remove {
		if !slices.Contains(groups, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return want, fmt.Errorf("%s has no IdP group %s", target, strings.Join(missing, ", "))
	}
	groups = slices.DeleteFunc(append(groups, add...), func(g string) bool { return slices.Contains(remove, g) })
	if id == "" {
		want.IdPGroups = groups
	} else {
		if want.Setups == nil {
			want.Setups = map[string]fleet.SetupAdmins{}
		}
		want.Setups[id] = fleet.SetupAdmins{IdPGroups: groups}
	}
	want.Normalize()
	if len(want.AllIdPGroups()) == 0 {
		if old == nil {
			return want, fmt.Errorf("pass --idp-group: %s has no admins yet", target)
		}
		return want, fmt.Errorf("that leaves account %s without IdP groups: remove it with bedrock-admin fleet account remove %s", account, account)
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
	if len(want.AllIdPGroups()) == 0 {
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
	diff("IdP groups", old.IdPGroups, want.IdPGroups)
	ids := append(old.SetupIDs(), want.SetupIDs()...)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		diff("setup "+id+" IdP groups", old.Setups[id].IdPGroups, want.Setups[id].IdPGroups)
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

func (a *App) fleetAccountSetCmd() *cobra.Command {
	var bucket, region, name string
	var add, remove []string
	cmd := &cobra.Command{
		Use:   "set <account-id>[/<id>]",
		Short: "Map IdP groups to an account's or a setup's admins, or change them",
		Long: `fleet account set lets the people of --idp-group (a group of your identity provider) see, in the
fleet web app, every setup of the account and their users, including setups installed later; with
<account-id>/<id>, only that setup (an account can host several). Repeat --idp-group for more.
--remove-idp-group takes one away from the same target, and --name sets the name shown next to the
account ID (--name "" removes it; the web app's account_names setting wins over it).

It writes _accounts/<account-id>.json to the report bucket; the web app picks it up at its next
sync, and people already signed in at their next group check. It asks before changing anything
unless --yes is given; --dry-run only shows what it would do.`,
		Example: `  bedrock-admin fleet account set 111122223333 --idp-group bedrock-team-a-admins --name team-a
  bedrock-admin fleet account set 111122223333/dev --idp-group bedrock-dev-team
  bedrock-admin fleet account set 111122223333 --remove-idp-group bedrock-old-admins`,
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
				return errors.New("pass --idp-group, --remove-idp-group or --name")
			}
			for _, g := range append(slices.Clone(add), remove...) {
				if err := fleet.CheckIdPGroup(g); err != nil {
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
	fl.StringSliceVar(&add, "idp-group", nil, "identity provider group whose people may see the account (or the setup) in the web app; repeat for more")
	fl.StringSliceVar(&remove, "remove-idp-group", nil, "IdP group to take away; repeat for more")
	fl.StringVar(&name, "name", "", "name shown next to the account ID in the web app")
	return cmd
}

func (a *App) fleetAccountRemoveCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "remove <account-id>[/<id>]",
		Short: "Stop an account's (or a setup's) admins seeing it in the web app",
		Long: `fleet account remove deletes _accounts/<account-id>.json: none of the account's admins, account-wide
or per setup, see it in the web app any more (from its next sync; signed-in people at their next
group check). With <account-id>/<id>, it removes only that setup's own admins. The setups and
reports stay. It asks before changing anything unless --yes is given; --dry-run only shows what it
would do.`,
		Example: `  bedrock-admin fleet account remove 111122223333/dev
  bedrock-admin fleet account remove 111122223333`,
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
	Accounts []fleet.AccountAdmin `json:"accounts"`
	Problems []string             `json:"problems,omitempty"`
}

func (a *App) fleetAccountListCmd() *cobra.Command {
	var bucket, region string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the account admins of the report bucket",
		Long: `fleet account list shows, for the central admin, each account with admins: its name, the IdP
groups that see the whole account, and those that see one setup (as <id>: <groups>).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, rb, err := a.ownerBucket(ctx, bucket, region)
			if err != nil {
				return err
			}
			accounts, problems, err := fleet.ReadAccountAdmins(ctx, c.S3In(rb.Region), rb.Name)
			if err != nil {
				return err
			}
			defer a.warnAll(problems)
			if a.JSON {
				return a.writeJSON(FleetAccountsJSON{Accounts: nonNil(accounts), Problems: problems})
			}
			if len(accounts) == 0 {
				a.printf("No account admins in s3://%s: add them with bedrock-admin fleet account set.\n", rb.Name)
				return nil
			}
			writeTabs(a, []string{"ACCOUNT", "NAME", "IDP GROUPS", "SETUPS"}, accountRows(accounts))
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
			setups = append(setups, id+": "+strings.Join(m.Setups[id].IdPGroups, ", "))
		}
		rows[i] = []string{m.Account, m.Name, cmp.Or(strings.Join(m.IdPGroups, ", "), "-"), cmp.Or(strings.Join(setups, "; "), "-")}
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
