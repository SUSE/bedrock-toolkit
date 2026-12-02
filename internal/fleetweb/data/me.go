package data

import (
	"cmp"
	"slices"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// Me is a Bedrock user's own usage in one month, for My usage: nothing of other people, setups or
// totals.
type Me struct {
	Self   Self
	Region string
	Month  string
	// Live is true when Month is the month of the setup's latest report: Status, SpendUSD and
	// LimitUSD are then that month's. For an earlier month they are today's, as the app keeps no
	// past ones.
	Live bool
	// Found is false when the setup's latest report has no row for the user (the setup doesn't send
	// emails, or the user isn't in it).
	Found bool
	// CountsOnly is true when the setup's latest report lists no people (include_emails is false,
	// an older reporter, or onboarded users with an empty people list).
	CountsOnly bool
	Status     string // "active", "paused" or "not set up"
	SpendUSD   float64
	LimitUSD   float64
	// Tracked is true when the setup's usage files have the user's spend in Month (include_emails).
	Tracked     bool
	TrackedUSD  float64
	ForecastUSD *float64
	Days        []fleet.DayUsage
	Models      []usage.Amount
	// Pending is true when Month is the current month and isn't billed yet (its first day) but the
	// month before has the user's usage: Tracked is false for that, not because the setup sends
	// counts only.
	Pending bool
	// Months are up to the last MeMonths months' tracked spend up to the current month, oldest
	// first: months before the user's first are left out down to MeMinMonths. Nil without tracked
	// spend.
	Months []MonthUSD
	// Options are the months the user can pick, newest first: every month in the app's retention
	// window (Months) that has the user's tracked usage (or their setup's latest report month),
	// plus the current month.
	Options []string
	// PrevMonth is the month before Month; PrevDays the user's days in it, nil without them, and
	// PrevUSD their spend in it, nil without a row.
	PrevMonth string
	PrevDays  []fleet.DayUsage
	PrevUSD   *float64
	AsOf      string
}

// MonthUSD is one month's spend.
type MonthUSD struct {
	Month string
	USD   float64
}

// MeMonths is how many months My usage shows at most, and MeMinMonths at least.
const (
	MeMonths    = 12
	MeMinMonths = 6
)

// Me is the caller's own usage in month ("" for the current one); nil when they aren't a Bedrock
// user of a reporting setup. The caller checks month.
func (s *Snapshot) Me(a Access, month string, now time.Time) *Me {
	self := a.Self
	if self.Role == "" {
		return nil
	}
	cur := now.UTC().Format("2006-01")
	m := &Me{Self: self, Month: cmp.Or(month, cur), Status: "not set up"}
	key := fleet.Key(self.Account, self.ID)
	var reportMonth string
	for _, r := range s.Reports {
		if r.Account != self.Account || r.ID != self.ID {
			continue
		}
		if m.Self.DisplayID == "" {
			m.Self.DisplayID = r.DisplayID
		}
		m.Region, m.Live = r.Region, r.Month == m.Month
		if len(r.People) == 0 && (r.Users.Onboarded > 0 || r.IncludeEmails == nil || !*r.IncludeEmails) {
			m.CountsOnly = true
		}
		for _, p := range r.People {
			if p.Role != self.Role {
				continue
			}
			m.Found, m.SpendUSD, m.LimitUSD, reportMonth = true, p.SpendUSD, p.LimitUSD, r.Month
			switch {
			case !p.SetUp:
				m.Status = "not set up"
			case p.Paused:
				m.Status = "paused"
			default:
				m.Status = "active"
			}
		}
	}
	t, err := time.Parse("2006-01", m.Month)
	if err != nil {
		return m
	}
	m.PrevMonth = t.AddDate(0, -1, 0).Format("2006-01")
	if p, u := s.person(m.Month, key, self.Role); p != nil {
		m.Tracked, m.TrackedUSD, m.Models, m.AsOf = true, p.TrackedUSD, slices.Clone(p.Models), u.AsOf
		slices.SortStableFunc(m.Models, func(a, b usage.Amount) int { return cmp.Compare(b.USD, a.USD) })
		m.Days = personDays(m.Month, p, u, now)
		if m.Month == cur {
			m.ForecastUSD = fleet.Forecast(m.Month, m.Days, now)
		}
	}
	if p, u := s.person(m.PrevMonth, key, self.Role); p != nil {
		v := p.TrackedUSD
		m.PrevUSD, m.PrevDays = &v, personDays(m.PrevMonth, p, u, now)
		m.Pending = !m.Tracked && m.Month == cur
	}
	m.Months, m.Options = s.meMonths(key, self.Role, cur, reportMonth)
	return m
}

// meMonths are the role's tracked spend in the last MeMonths months up to cur, from its first month
// but at least MeMinMonths, oldest first (nil without any), and the months within the retention
// window (Months) that have the user's tracked usage (or reportMonth) plus cur, newest first.
func (s *Snapshot) meMonths(key, role, cur, reportMonth string) ([]MonthUSD, []string) {
	t, _ := time.Parse("2006-01", cur)
	var months []MonthUSD
	first := -1
	for i := MeMonths - 1; i >= 0; i-- {
		mo := t.AddDate(0, -i, 0).Format("2006-01")
		x := MonthUSD{Month: mo}
		if p, _ := s.person(mo, key, role); p != nil {
			x.USD = p.TrackedUSD
			if first < 0 {
				first = len(months)
			}
		}
		months = append(months, x)
	}
	var trend []MonthUSD
	if first >= 0 {
		trend = months[min(first, MeMonths-MeMinMonths):]
	}
	kept := fleet.LastMonths(cur, Months)
	have := map[string]bool{cur: true}
	if reportMonth != "" {
		have[reportMonth] = true
	}
	for _, mo := range kept {
		if p, _ := s.person(mo, key, role); p != nil {
			have[mo] = true
		}
	}
	var opts []string
	for _, mo := range slices.Backward(kept) {
		if have[mo] {
			opts = append(opts, mo)
		}
	}
	return trend, opts
}

// person is the role's row in the setup's usage of month.
func (s *Snapshot) person(month, key, role string) (*usage.FleetPerson, *usage.FleetUsage) {
	u := s.Usage[month][key]
	if u == nil {
		return nil, nil
	}
	for i := range u.People {
		if u.People[i].Role == role {
			return &u.People[i], u
		}
	}
	return nil, nil
}

// personDays are the person's days of month, with the setup's partial days marked, like the
// fleet's daily spend.
func personDays(month string, p *usage.FleetPerson, u *usage.FleetUsage, now time.Time) []fleet.DayUsage {
	spent := map[string]float64{}
	for _, d := range p.Days {
		spent[d.Date] = d.USD
	}
	var oldest time.Time
	if t, err := time.Parse(time.RFC3339, u.AsOf); err == nil {
		oldest = t
	}
	partial := usage.PartialFrom(month, oldest, now)
	var out []fleet.DayUsage
	for _, date := range usage.Dates(month, now) {
		out = append(out, fleet.DayUsage{Date: date, TrackedUSD: spent[date], Partial: partial != "" && date >= partial})
	}
	return out
}
