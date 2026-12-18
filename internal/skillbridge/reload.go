package skillbridge

import (
	"github.com/famclaw/famclaw/internal/config"
)

// ReloadReloader adapts the skill Registry to the reload.Reloader contract so
// config.yaml changes to skills.dir, skills.role_enablement, and the seccheck
// install gate apply at runtime instead of requiring a restart. It mirrors
// mcp.ReloadReloader.
type ReloadReloader struct{ Registry *Registry }

// ReloadConfig swaps the registry's mutable configuration from the new config:
// the skills root directory, the per-role enablement map, and the install-time
// security gate. The scanner and report sink are constructed once at startup
// and are not touched here.
func (r ReloadReloader) ReloadConfig(cfg *config.Config) error {
	return r.Registry.Reload(
		cfg.Skills.Dir,
		cfg.Skills.RoleEnablement,
		InstallConfig{
			Enabled:      cfg.SecCheck.Enabled,
			AutoSecCheck: cfg.SecCheck.AutoSecCheck,
			BlockOnFail:  cfg.SecCheck.BlockOnFail,
			Paranoia:     cfg.SecCheck.Paranoia,
		},
	)
}
