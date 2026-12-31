// Package plans defines per-plan resource limits. v1 monetises features and
// scale, never tokens.
package plans

// Limits is the resource envelope of a plan. The number of API keys a user
// may hold is not limited.
type Limits struct {
	// Platform anti-abuse limits. PlatformRPD <= 0 disables the platform
	// gateway for the plan; other zero values mean unlimited.
	PlatformRPM int `json:"platform_rpm"`
	PlatformRPD int `json:"platform_rpd"`
	PlatformTPM int `json:"platform_tpm"`
	PlatformTPD int `json:"platform_tpd"`
}

// PlatformAllowed reports whether the plan may call the platform gateway.
func (l Limits) PlatformAllowed() bool { return l.PlatformRPD > 0 }

var byPlan = map[string]Limits{
	"free": {PlatformRPM: 10, PlatformRPD: 100, PlatformTPM: 20_000, PlatformTPD: 100_000},
	"plus": {PlatformRPM: 30, PlatformRPD: 1_000, PlatformTPM: 100_000, PlatformTPD: 1_000_000},
	"pro":  {PlatformRPM: 60, PlatformRPD: 5_000, PlatformTPM: 500_000, PlatformTPD: 5_000_000},
	"team": {PlatformRPM: 120, PlatformRPD: 20_000, PlatformTPM: 1_000_000, PlatformTPD: 20_000_000},
}

// For returns the limits of a plan, defaulting to free.
func For(plan string) Limits {
	if l, ok := byPlan[plan]; ok {
		return l
	}
	return byPlan["free"]
}
