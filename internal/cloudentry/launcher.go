package cloudentry

import (
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
)

type TenantSpec = tenant.TenantSpec

type Launcher = tenant.Launcher

const tenantProbeInterval = 250 * time.Millisecond
