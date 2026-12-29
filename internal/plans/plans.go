// Package plans defines per-plan resource limits. v1 monetises features and
// scale, never tokens.
package plans

// Limits is the resource envelope of a plan.
type Limits struct {
	Credentials int `json:"credentials"`
	Tokens      int `json:"tokens"`
	// Platform pool anti-abuse limits. PlatformRPD <= 0 disables the platform
	// pool for the plan; other zero values mean unlimited.
	PlatformRPM int `json:"platform_rpm"`
	PlatformRPD int `json:"platform_rpd"`
	PlatformTPM int `json:"platform_tpm"`
	PlatformTPD int `json:"platform_tpd"`
}

// PlatformAllowed reports whether the plan may use the platform key pool.
func (l Limits) PlatformAllowed() bool { return l.PlatformRPD > 0 }

var byPlan = map[string]Limits{
	"free": {Credentials: 3, Tokens: 1, PlatformRPM: 10, PlatformRPD: 100, PlatformTPM: 20_000, PlatformTPD: 100_000},
	"plus": {Credentials: 20, Tokens: 5, PlatformRPM: 30, PlatformRPD: 1_000, PlatformTPM: 100_000, PlatformTPD: 1_000_000},
	"pro":  {Credentials: 100, Tokens: 20, PlatformRPM: 60, PlatformRPD: 5_000, PlatformTPM: 500_000, PlatformTPD: 5_000_000},
	"team": {Credentials: 1000, Tokens: 100, PlatformRPM: 120, PlatformRPD: 20_000, PlatformTPM: 1_000_000, PlatformTPD: 20_000_000},
}

// For returns the limits of a plan, defaulting to free.
func For(plan string) Limits {
	if l, ok := byPlan[plan]; ok {
		return l
	}
	return byPlan["free"]
}
