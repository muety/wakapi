package helpers

import (
	"net/url"
	"strings"

	"github.com/muety/wakapi/config"
)

// PublicHostname returns the host name of the configured public URL to identify the current instance (e.g. in badges or mail footers).
// Falls back to the given default value if no public URL is configured.
func PublicHostname(fallback string) string {
	cfg := config.Get()
	if cfg.Server.PublicNetUrl != nil && cfg.Server.PublicNetUrl.Hostname() != "" {
		return cfg.Server.PublicNetUrl.Hostname()
	}
	if publicUrl := strings.TrimSpace(cfg.Server.GetPublicUrl()); publicUrl != "" {
		if parsed, err := url.Parse(publicUrl); err == nil && parsed.Hostname() != "" {
			return parsed.Hostname()
		}
	}
	return fallback
}
