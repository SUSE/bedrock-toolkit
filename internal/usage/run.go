package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DailyRun is the Lambda's daily run: each user's usage file and, with central reporting on, the
// setup's fleet usage, for this month and, on the 1st and 2nd, last month too (billing lags a day).
type DailyRun struct {
	Account, ID string
	Source      Source
	Users       []User
	// PutUsage writes a user's file to the cost export bucket.
	PutUsage func(ctx context.Context, key string, v any) error
	// PutFleet writes the fleet usage to the central bucket; nil with central reporting off.
	PutFleet func(ctx context.Context, month string, v FleetUsage) error
	// FleetPeople adds each user's spend to the fleet usage (the setup's include_emails).
	FleetPeople bool
	Now         time.Time
	// Lines, if set, gets each month's lines after the files are written.
	Lines func(month string, lines []Line)
}

// DailyMonths are the months a daily run at now writes.
func DailyMonths(now time.Time) []string {
	now = now.UTC()
	this := now.Format("2006-01")
	if now.Day() <= 2 {
		return []string{now.AddDate(0, 0, -now.Day()).Format("2006-01"), this}
	}
	return []string{this}
}

// Run writes the files; it goes on after a failed file and returns every error.
func (d DailyRun) Run(ctx context.Context, log func(string, ...any)) error {
	var errs []error
	for _, month := range DailyMonths(d.Now) {
		var lines []Line
		export, err := ReadExport(ctx, d.Source, month, func(l Line) { lines = append(lines, l) })
		if err != nil {
			errs = append(errs, fmt.Errorf("reading the cost export of %s: %w", month, err))
			continue
		}
		written := 0
		mine := UserFiles(month, d.ID, lines, d.Users, d.Now)
		for _, f := range mine {
			if f.Role == "" {
				continue
			}
			if err := d.PutUsage(ctx, UsageKey(d.ID, f.Role, month), f); err != nil {
				errs = append(errs, fmt.Errorf("writing %s's usage of %s: %w", f.Role, month, err))
				continue
			}
			written++
		}
		// Rows scanned and lines kept: memory follows the lines, so a growing count shows in the
		// log before the Lambda's memory runs out.
		log("%s: %d export files, %d rows scanned, %d lines kept, %d usage files", month, export.Files, export.Rows, len(lines), written)
		if d.Lines != nil {
			d.Lines(month, lines)
		}
		if d.PutFleet != nil {
			fu := BuildFleetUsage(d.Account, d.ID, month, lines, d.Users, d.Now)
			if !export.Written.IsZero() {
				fu.ExportAt = export.Written.UTC().Format(time.RFC3339)
			}
			if d.FleetPeople {
				fu.People = FleetPeople(mine)
			}
			if err := d.PutFleet(ctx, month, fu); err != nil {
				errs = append(errs, fmt.Errorf("writing the fleet usage of %s: %w", month, err))
			}
		}
	}
	return errors.Join(errs...)
}

// PeakRSS is the most memory the process has held (VmHWM in /proc/self/status), in bytes; 0 where
// there is no /proc, as outside Linux.
func PeakRSS() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	return vmHWM(string(b))
}

func vmHWM(status string) int64 {
	for line := range strings.Lines(status) {
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return kb << 10
		}
	}
	return 0
}
