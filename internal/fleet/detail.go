package fleet

import (
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/usage"
)

// SetupDetail is one setup's report: fleet show and the web app's setup page.
type SetupDetail struct {
	Report Report `json:"report"`
	// Month is the month of the usage; Compare the month compared to ("" for none).
	Month   string     `json:"month"`
	Compare string     `json:"compare,omitempty"`
	Stats   SetupStats `json:"stats"`
	// Days is Month's daily usage; CompareDays the compare month's.
	Days        []DayUsage     `json:"days"`
	CompareDays []DayUsage     `json:"compare_days,omitempty"`
	Products    []ProductUsage `json:"products"`
	Regions     []SliceUsage   `json:"regions"`
	Models      []SliceUsage   `json:"models"`
	// Users are the setup's users with their spend and forecast; NotListed says why there are none
	// when the setup sends counts only.
	Users     []UserRow `json:"users"`
	NotListed string    `json:"not_listed,omitempty"`
}

// Detail builds r's SetupDetail: cur and prev are its usage files of month and of the compare
// month (nil for none); compare is "" for no comparison.
func Detail(r Report, cur, prev *usage.FleetUsage, month, compare string, now time.Time) SetupDetail {
	d := SetupDetail{Report: r, Month: month, Compare: compare, Stats: StatsOf(r, cur, prev, month, compare, Pick{}, now),
		Days: []DayUsage{}, Products: []ProductUsage{}, Regions: []SliceUsage{}, Models: []SliceUsage{}, Users: []UserRow{}}
	if cur != nil && cur.Month == month {
		us := map[string]*usage.FleetUsage{Key(r.Account, r.ID): cur}
		d.Days = UsageByDay(us, month, Pick{}, now)
		d.Products = UsageByProduct(us, Pick{})
		d.Regions = UsageByRegion(us, "")
		d.Models = UsageByModel(us, "")
	}
	if compare != "" && prev != nil {
		d.CompareDays = UsageByDay(map[string]*usage.FleetUsage{Key(r.Account, r.ID): prev}, compare, Pick{}, now)
	}
	if r.Users.Onboarded > 0 {
		if len(r.People) == 0 {
			d.NotListed = NoPeopleWhy(r)
		}
		d.Users = append(d.Users, ListUsers([]Report{r}, "", nil).Users...)
	}
	return d
}
