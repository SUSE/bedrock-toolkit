package data

import (
	"cmp"
	"slices"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// Me is a Bedrock user's own usage, for My usage: nothing of other people, setups or totals.
type Me struct {
	Self   Self
	Region string
	Month  string
	// Found is false when this month's report has no row for the user (the setup doesn't send
	// emails, or the user isn't in it).
	Found    bool
	Status   string // "active", "paused" or "not set up"
	SpendUSD float64
	LimitUSD float64
	// Tracked is true when the setup's usage files have the user's spend (include_emails).
	Tracked     bool
	TrackedUSD  float64
	ForecastUSD *float64
	Days        []fleet.DayUsage
	Models      []usage.Amount
	// Pending is true when the month isn't billed yet (its first day) but the month before has the
	// user's usage: Tracked is false for that, not because the setup sends counts only.
	Pending bool
	// Months are up to the last MeMonths months' tracked spend, oldest first: months before the
	// user's first are left out down to MeMinMonths. Nil without tracked spend.
	Months []MonthUSD
	// PrevMonth is the month before Month; PrevDays the user's days in it, nil without them.
	PrevMonth string
	PrevDays  []fleet.DayUsage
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

// Me is the caller's own usage; nil when they aren't a Bedrock user of a reporting setup.
func (s *Snapshot) Me(a Access, now time.Time) *Me {
	self := a.Self
	if self.Role == "" {
		return nil
	}
	m := &Me{Self: self, Month: now.UTC().Format("2006-01"), Status: "not set up"}
	key := fleet.Key(self.Account, self.ID)
	for _, r := range s.Reports {
		if r.Account != self.Account || r.ID != self.ID {
			continue
		}
		m.Region, m.Month = r.Region, r.Month
		for _, p := range r.People {
			if p.Role != self.Role {
				continue
			}
			m.Found, m.SpendUSD, m.LimitUSD = true, p.SpendUSD, p.LimitUSD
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
	month, err := time.Parse("2006-01", m.Month)
	if err != nil {
		return m
	}
	first := -1
	m.PrevMonth = month.AddDate(0, -1, 0).Format("2006-01")
	for i := MeMonths - 1; i >= 0; i-- {
		mo := month.AddDate(0, -i, 0).Format("2006-01")
		p, u := s.person(mo, key, self.Role)
		if p == nil {
			m.Months = append(m.Months, MonthUSD{Month: mo})
			continue
		}
		if first < 0 {
			first = len(m.Months)
		}
		if mo == m.PrevMonth {
			m.PrevDays = personDays(mo, p, u, now)
		}
		m.Months = append(m.Months, MonthUSD{Month: mo, USD: p.TrackedUSD})
		if mo == m.Month {
			m.Tracked, m.TrackedUSD, m.Models, m.AsOf = true, p.TrackedUSD, slices.Clone(p.Models), u.AsOf
			slices.SortStableFunc(m.Models, func(a, b usage.Amount) int { return cmp.Compare(b.USD, a.USD) })
			m.Days = personDays(mo, p, u, now)
			m.ForecastUSD = fleet.Forecast(mo, m.Days, now)
		}
	}
	if first < 0 {
		m.Months = nil
	} else {
		m.Months = m.Months[min(first, MeMonths-MeMinMonths):]
	}
	if !m.Tracked {
		if p, _ := s.person(month.AddDate(0, -1, 0).Format("2006-01"), key, self.Role); p != nil {
			m.Pending = true
		}
	}
	return m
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
