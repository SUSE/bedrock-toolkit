package web

import (
	"fmt"
	"net/http"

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
	Months  []breakRow
	Models  []breakRow
	Days    []breakRow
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
	mp.Months = bars(len(m.Months), func(i int) (string, float64) {
		return shortMonth(m.Months[len(m.Months)-1-i].Month), m.Months[len(m.Months)-1-i].USD
	})
	mp.Models = bars(len(m.Models), func(i int) (string, float64) { return m.Models[i].Key, m.Models[i].USD })
	mp.Days = bars(len(m.Days), func(i int) (string, float64) {
		d := m.Days[len(m.Days)-1-i]
		return d.Date, d.TrackedUSD
	})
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
