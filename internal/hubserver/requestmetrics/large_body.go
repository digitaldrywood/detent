package requestmetrics

import (
	"net/http"
	"strings"
	"sync"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
)

const (
	MaxInFlightLargeBodiesPerCaller  = 8
	MaxInFlightLargeBodiesPerService = 64
	largeBodyAdmittedContextKey      = "hub_large_body_admitted"
	runnerBudgetExemptContextKey     = "hub_runner_budget_exempt"
)

type LargeBodyAdmission struct {
	mu       sync.Mutex
	inFlight int
	callers  map[string]int
}

func (a *LargeBodyAdmission) Acquire(caller string) (func(), bool) {
	if a == nil {
		return func() {}, true
	}
	if caller == "" {
		caller = "anonymous"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight >= MaxInFlightLargeBodiesPerService {
		return nil, false
	}
	if a.callers[caller] >= MaxInFlightLargeBodiesPerCaller {
		return nil, false
	}
	if a.callers == nil {
		a.callers = make(map[string]int, MaxInFlightLargeBodiesPerService)
	}
	a.callers[caller]++
	a.inFlight++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.inFlight--
			if n := a.callers[caller] - 1; n <= 0 {
				delete(a.callers, caller)
			} else {
				a.callers[caller] = n
			}
		})
	}, true
}

func LargeBodyCallerFromRequest(r *http.Request) string {
	if r == nil {
		return "anonymous"
	}
	scheme, token, ok := strings.Cut(strings.TrimSpace(r.Header.Get(echo.HeaderAuthorization)), " ")
	if ok && strings.EqualFold(scheme, "Bearer") {
		if token = strings.TrimSpace(token); token != "" {
			return "bearer:" + apikey.HashToken(token)
		}
	}
	return "anonymous"
}

func LargeBodyAdmitted(c echo.Context) bool {
	if c == nil {
		return false
	}
	admitted, ok := c.Get(largeBodyAdmittedContextKey).(bool)
	return ok && admitted
}

func MarkLargeBodyAdmitted(c echo.Context) {
	if c != nil {
		c.Set(largeBodyAdmittedContextKey, true)
	}
}

func BudgetExempt(c echo.Context) bool {
	if c == nil {
		return false
	}
	exempt, ok := c.Get(runnerBudgetExemptContextKey).(bool)
	return ok && exempt
}

func MarkBudgetExempt(c echo.Context) {
	if c != nil {
		c.Set(runnerBudgetExemptContextKey, true)
	}
}
