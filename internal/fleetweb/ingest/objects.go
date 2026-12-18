// Package ingest keeps the fleet web app's store in step with the central bucket: in event mode
// from S3 notifications on an SQS queue, otherwise (or while the queue fails) by re-syncing the
// bucket on a timer. Both paths fetch only changed objects and write them with idempotent upserts.
package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// MaxObjectSize is the largest object read; larger ones are recorded as invalid.
const MaxObjectSize = 4 << 20

var (
	reportKey = regexp.MustCompile(`^(\d{12})/([^/]+)\.json$`)
	usageKey  = regexp.MustCompile(`^(\d{12})/([^/]+)/usage/(\d{4}-\d{2})\.json$`)
	groupKey  = regexp.MustCompile(`^` + regexp.QuoteMeta(fleet.GroupsPrefix) + `([^/]+)\.json$`)
	accKey    = regexp.MustCompile(`^` + regexp.QuoteMeta(fleet.AccountsPrefix) + `([^/]+)\.json$`)
)

// Classify says what the object at key is: store.KindReport, KindUsage, KindGroup, KindAccount or
// KindAccountDefaults, with the usage file's month; ok is false for keys the app ignores.
func Classify(key string) (kind, month string, ok bool) {
	if m := usageKey.FindStringSubmatch(key); m != nil {
		return store.KindUsage, m[3], true
	}
	if groupKey.MatchString(key) {
		return store.KindGroup, "", true
	}
	if key == fleet.AccountDefaultsKey {
		return store.KindAccountDefaults, "", true
	}
	if accKey.MatchString(key) {
		return store.KindAccount, "", true
	}
	if reportKey.MatchString(key) {
		return store.KindReport, "", true
	}
	return "", "", false
}

// Check validates body as the kind of object key holds, as the CLI does when it reads the bucket.
func Check(key, kind string, body []byte) error {
	dec := func(v any) error {
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(v); err != nil {
			return fmt.Errorf("not a %s: %w", kind, err)
		}
		return nil
	}
	switch kind {
	case store.KindReport:
		var r fleet.Report
		if err := dec(&r); err != nil {
			return err
		}
		if fleet.Key(r.Account, r.ID) != key {
			return fmt.Errorf("says it is account %s, id %s", r.Account, r.ID)
		}
	case store.KindUsage:
		var u usage.FleetUsage
		if err := dec(&u); err != nil {
			return err
		}
		if fleet.UsageKey(u.Account, u.ID, u.Month) != key {
			return fmt.Errorf("says it is account %s, id %s, month %s", u.Account, u.ID, u.Month)
		}
	case store.KindGroup:
		var g fleet.Group
		if err := dec(&g); err != nil {
			return err
		}
		if fleet.GroupKey(g.Name) != key {
			return fmt.Errorf("says it is group %q", g.Name)
		}
		return g.Check()
	case store.KindAccount:
		var a fleet.AccountAdmin
		if err := dec(&a); err != nil {
			return err
		}
		if fleet.AccountKey(a.Account) != key {
			return fmt.Errorf("says it is account %q", a.Account)
		}
		return a.Check()
	case store.KindAccountDefaults:
		var d fleet.AccountDefaults
		if err := dec(&d); err != nil {
			return err
		}
		return d.Check()
	default:
		return errors.New("unknown kind " + kind)
	}
	return nil
}
