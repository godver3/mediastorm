package indexer

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"novastream/internal/urlredact"
)

// Search and caps errors wrap the request URL, which carries the indexer API
// key; they are passed through urlredact.Error before being returned/logged.
func TestStealthErrorsRedactAPIKey(t *testing.T) {
	cause := errors.New("connection refused")
	err := urlredact.Error(&url.Error{Op: "Get", URL: "http://127.0.0.1:8191/api?apikey=SECRET&t=caps", Err: cause})
	if strings.Contains(err.Error(), "SECRET") || !errors.Is(err, cause) {
		t.Fatalf("got %v", err)
	}
}
