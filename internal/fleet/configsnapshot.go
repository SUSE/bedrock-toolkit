package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/SUSE/bedrock-toolkit/internal/awsx"
	"github.com/SUSE/bedrock-toolkit/internal/config"
)

// ConfigSnapshot is a point-in-time YAML snapshot of the effective bedrock.yaml last applied.
// It is kept out of the Lambda's REPORT_SETUP env var (4 KB total ceiling) by storing it in the
// setup's own cost-export bucket at <snapshot_prefix>/config.json, where the daily Lambda reads
// it with a single-key s3:GetObject grant.
type ConfigSnapshot struct {
	AppliedAt time.Time `json:"applied_at"`
	YAML      string    `json:"yaml"`
}

// ConfigSnapshotKey returns the S3 key inside the setup's cost-export bucket where apply writes
// the ConfigSnapshot JSON for the daily Lambda to attach to daily reports.
func ConfigSnapshotKey(snapshotPrefix string) string {
	p := strings.Trim(snapshotPrefix, "/")
	if p == "" {
		p = config.DefaultSnapshotPrefix
	}
	return p + "/config.json"
}

// BuildConfigSnapshot marshals the effective bedrock.yaml config into a ConfigSnapshot. When
// cfg.Report.Emails() is false, email addresses and personal names are redacted before marshaling.
func BuildConfigSnapshot(cfg *config.Config, appliedAt time.Time) (*ConfigSnapshot, error) {
	if cfg == nil {
		return nil, nil
	}
	cp := cloneConfig(cfg)
	if disp := cfg.Display(); disp != "" {
		cp.ID = disp
	}
	if !cfg.Report.Emails() {
		redactConfigEmails(&cp)
	}
	b, err := config.Marshal(&cp)
	if err != nil {
		return nil, err
	}
	return &ConfigSnapshot{
		AppliedAt: appliedAt.UTC().Truncate(time.Second),
		YAML:      string(b),
	}, nil
}

func cloneConfig(cfg *config.Config) config.Config {
	cp := *cfg
	cp.LegacyBlock = nil
	cp.Path = ""
	if cfg.Models != nil {
		cp.Models = append([]string(nil), cfg.Models...)
	}
	if cfg.Defaults.LimitUSD != nil {
		v := *cfg.Defaults.LimitUSD
		cp.Defaults.LimitUSD = &v
	}
	if cfg.Defaults.PauseAtPercent != nil {
		v := *cfg.Defaults.PauseAtPercent
		cp.Defaults.PauseAtPercent = &v
	}
	if cfg.Defaults.AlertAtPercent != nil {
		v := append([]int(nil), (*cfg.Defaults.AlertAtPercent)...)
		cp.Defaults.AlertAtPercent = &v
	}
	if cfg.Defaults.AdditionalNotifyEmails != nil {
		cp.Defaults.AdditionalNotifyEmails = append([]string(nil), cfg.Defaults.AdditionalNotifyEmails...)
	}
	if cfg.CostExport.Tags != nil {
		cp.CostExport.Tags = make(map[string]string, len(cfg.CostExport.Tags))
		for k, v := range cfg.CostExport.Tags {
			cp.CostExport.Tags[k] = v
		}
	}
	if cfg.WebSearch.ExcludeDomains != nil {
		cp.WebSearch.ExcludeDomains = append([]string(nil), cfg.WebSearch.ExcludeDomains...)
	}
	if cfg.DataRetention.Regions != nil {
		cp.DataRetention.Regions = append([]string(nil), cfg.DataRetention.Regions...)
	}
	if cfg.Report.IncludeEmails != nil {
		v := *cfg.Report.IncludeEmails
		cp.Report.IncludeEmails = &v
	}
	if cfg.Users != nil {
		cp.Users = make([]config.User, len(cfg.Users))
		for i, u := range cfg.Users {
			cu := u
			if u.LimitUSD != nil {
				v := *u.LimitUSD
				cu.LimitUSD = &v
			}
			if u.PauseAtPercent != nil {
				v := *u.PauseAtPercent
				cu.PauseAtPercent = &v
			}
			if u.AlertAtPercent != nil {
				v := append([]int(nil), (*u.AlertAtPercent)...)
				cu.AlertAtPercent = &v
			}
			if u.AdditionalNotifyEmails != nil {
				cu.AdditionalNotifyEmails = append([]string(nil), u.AdditionalNotifyEmails...)
			}
			cp.Users[i] = cu
		}
	}
	return cp
}

const redactedEmail = "redacted@example.invalid"

func redactConfigEmails(cfg *config.Config) {
	if strings.Contains(cfg.Defaults.Notify, "@") {
		cfg.Defaults.Notify = redactedEmail
	}
	for i := range cfg.Defaults.AdditionalNotifyEmails {
		cfg.Defaults.AdditionalNotifyEmails[i] = redactedEmail
	}
	for i := range cfg.Users {
		u := &cfg.Users[i]
		u.Email = fmt.Sprintf("user-%d@redacted", i+1)
		u.Name = ""
		if u.Notify != "" && u.Notify != config.DefaultNotify {
			u.Notify = redactedEmail
		}
		for j := range u.AdditionalNotifyEmails {
			u.AdditionalNotifyEmails[j] = redactedEmail
		}
		if strings.Contains(u.IAMUser, "@") {
			u.IAMUser = "redacted"
		}
	}
}

// SendConfigSnapshot writes the ConfigSnapshot JSON to the setup's cost-export bucket so the daily
// Lambda can carry it forward without storing it in Lambda environment variables.
func SendConfigSnapshot(ctx context.Context, s3c *s3.Client, bucket, snapshotPrefix string, snap *ConfigSnapshot) error {
	if snap == nil || bucket == "" {
		return nil
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = s3c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(ConfigSnapshotKey(snapshotPrefix)),
		Body:        bytes.NewReader(b),
		ContentType: aws.String("application/json"),
	})
	return err
}

// ReadConfigSnapshot reads the ConfigSnapshot JSON from the setup's cost-export bucket. Missing
// objects and AccessDenied (e.g. a Lambda deployed before ReadConfigSnapshot was added) return
// (nil, nil) so reporting never fails on an absent snapshot.
func ReadConfigSnapshot(ctx context.Context, s3c *s3.Client, bucket, snapshotPrefix string) (*ConfigSnapshot, error) {
	if bucket == "" {
		return nil, nil
	}
	out, err := s3c.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(ConfigSnapshotKey(snapshotPrefix)),
	})
	if err != nil {
		var nk *stypes.NoSuchKey
		if errors.As(err, &nk) {
			return nil, nil
		}
		switch awsx.ErrorCode(err) {
		case "NoSuchKey", "NotFound", "AccessDenied", "403", "404":
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, err
	}
	var snap ConfigSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, err
	}
	if snap.YAML == "" {
		return nil, nil
	}
	return &snap, nil
}
