package catalog

import "testing"

// The document hands public_url to every client: no credentials in it, and
// nothing a client could not call.
func TestAPublishedPublicURLMustBeCallable(t *testing.T) {
	for raw, ok := range map[string]bool{
		"":                               true,
		"https://ingest.example.com":     true,
		"http://gw.internal:8080/base":   true,
		"https://u:p@ingest.example.com": false,
		"ftp://ingest.example.com":       false,
		"ingest.example.com":             false,
		"https://ingest.example.com?k=v": false,
	} {
		if err := checkPublicURL(raw); (err == nil) != ok {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
