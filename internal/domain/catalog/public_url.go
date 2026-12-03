package catalog

import (
	"fmt"
	"net/url"
)

// checkPublicURL refuses a published `public_url` the OpenAPI document could
// not hand out: absolute http(s), and no credentials, query or fragment.
func checkPublicURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("public_url must be an absolute http(s) URL with no credentials, query or fragment")
	}
	return nil
}
