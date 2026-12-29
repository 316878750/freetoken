// Package plans defines per-plan resource limits. v1 monetises features and
// scale, never tokens.
package plans

// Limits is the resource envelope of a plan.
type Limits struct {
	Credentials int `json:"credentials"`
	Tokens      int `json:"tokens"`
}

var byPlan = map[string]Limits{
	"free": {Credentials: 3, Tokens: 1},
	"plus": {Credentials: 20, Tokens: 5},
	"pro":  {Credentials: 100, Tokens: 20},
	"team": {Credentials: 1000, Tokens: 100},
}

// For returns the limits of a plan, defaulting to free.
func For(plan string) Limits {
	if l, ok := byPlan[plan]; ok {
		return l
	}
	return byPlan["free"]
}
