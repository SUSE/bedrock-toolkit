package web

import (
	"fmt"
	"net/http"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleet"
	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/data"
)

// mePage is My usage: the signed-in Bedrock user's own spend, and nothing of anyone else.
type mePage struct {
	*data.Me
	// SpendUSD is the tracked spend when the setup sends it, else the budget's spend.
	SpendUSD float64
	// UsedPercent is SpendUSD of the limit (0 without a limit).
	UsedPercent float64
	// LeftUSD is what's left of the limit, at least 0.
	LeftUSD float64
	Models  []breakRow
	// Charts are the admin dashboard's spend and trend charts, of the user's own spend only.
	Charts chartData
	// Account is the setup's account, with its name.
	Account string
}

// me is My usage. Admins without a personal role go to the dashboard; people without access get
// the no-access page.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p, snap, access, ok := s.signedIn(w, r, false)
	if !ok {
		return
	}
	if access.Self.Role == "" {
		if access.Admin() {
			http.Redirect(w, r, "/", http.StatusFound)
		} else {
			s.noAccess(w, r, p)
		}
		return
	}
	now := s.Now().UTC()
	m := snap.Me(access, now)
	pg := s.page(p, snap.For(access), query{By: "setup"}, now)
	pg.Title, pg.Nav = "My usage", "me"
	pg.Crumbs = []crumb{{"My usage", ""}}
	if !access.Admin() {
		// The no-admin sidebar has nothing about the fleet.
		pg.Setups, pg.Attention, pg.Problems = 0, nil, nil
	}
	mp := &mePage{Me: m, SpendUSD: m.SpendUSD, Account: accountLabel(s.names(), m.Self.Account)}
	if m.Tracked {
		mp.SpendUSD = m.TrackedUSD
	}
	if m.LimitUSD > 0 {
		mp.UsedPercent = mp.SpendUSD / m.LimitUSD * 100
		mp.LeftUSD = max(0, m.LimitUSD-mp.SpendUSD)
	}
	mp.Models = bars(len(m.Models), func(i int) (string, float64) { return m.Models[i].Key, m.Models[i].USD })
	mp.Charts = meCharts(m, now)
	switch {
	case !m.Found:
		pg.Info = "Your role isn't in your setup's latest report yet, so your limit and status are unknown."
	case m.Pending:
		pg.Info = fmt.Sprintf("Your usage for %s isn't billed yet: AWS bills each day about a day later, so it shows from the 2nd. Last month's is below.", longMonth(m.Month))
	case !m.Tracked:
		pg.Info = "Your setup sends the fleet counts only, not each person's usage, so only your budget's spend is shown. Your setup's admin decides what it sends."
	}
	pg.MyUsage = mp
	s.render(w, r, http.StatusOK, "me.html", pg)
}

// meCharts are My usage's charts: this month and last by day, with the forecast and the limit, and
// the months, the current one partial with its forecast remainder.
func meCharts(m *data.Me, now time.Time) chartData {
	var c chartData
	if m.Tracked {
		c.Series = append(c.Series, daySeries(m.Month, m.Days))
	} else {
		// Not billed yet, or not tracked: the month has no days, but the chart still names it.
		c.Series = append(c.Series, series{Name: shortMonth(m.Month), Month: m.Month})
	}
	if m.PrevDays != nil {
		c.Series = append(c.Series, daySeries(m.PrevMonth, m.PrevDays))
	}
	c.Forecast = forecastOf(c.Series[0], m.Month, m.ForecastUSD, now)
	if m.LimitUSD > 0 {
		l := m.LimitUSD
		c.Limit = &l
	}
	cm := now.UTC().Format("2006-01")
	for _, x := range m.Months {
		c.Trend = append(c.Trend, fleet.MonthUsage{Month: x.Month, TrackedUSD: x.USD, Partial: x.Month == cm})
	}
	if m.Month == cm {
		c.TrendForecast = m.ForecastUSD
	}
	return c
}

// bars are n rows of key and spend, with bars sized to the largest and shares of the total.
func bars(n int, row func(int) (string, float64)) []breakRow {
	out := make([]breakRow, 0, n)
	top, total := 0.0, 0.0
	for i := range n {
		k, v := row(i)
		out = append(out, breakRow{Key: k, USD: v})
		top, total = max(top, v), total+v
	}
	for i := range out {
		if top > 0 {
			out[i].Bar = out[i].USD / top * 100
		}
		if total > 0 {
			out[i].Share = out[i].USD / total * 100
		}
	}
	return out
}
