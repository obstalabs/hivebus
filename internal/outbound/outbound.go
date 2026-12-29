// Package outbound builds every HTTP client of hivebus. None of them follows a redirect.
package outbound

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// WO-482@v1: a server that answers with a redirect must not have the request, or the key it carries, sent on to
// another server. The redirect becomes an error that names only where it pointed.
type noRedirects struct {
	base http.RoundTripper
}

// Client returns a client over base, or over the default transport when base is nil, that refuses every redirect.
// WO-482@v1: the one way to get a client, so none follows a redirect
func Client(base http.RoundTripper) *http.Client {
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{Transport: noRedirects{base: base}}
}

// Unwrap returns the transport the requests go through.
// WO-482@v1: the transport below the refusal stays reachable
func (transport noRedirects) Unwrap() http.RoundTripper {
	return transport.base
}

// WO-482@v1: a reply in the 300s is an error here, with its body closed
func (transport noRedirects) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	if err != nil || response.StatusCode < http.StatusMultipleChoices || response.StatusCode >= http.StatusBadRequest {
		return response, err
	}
	_ = response.Body.Close()
	return nil, fmt.Errorf("the server answered %d, a redirect to %s; redirects are not followed",
		response.StatusCode, target(request.URL, response.Header.Get("Location")))
}

// WO-482@v1: only scheme and host of the target, quoted: the rest of a Location is the other side's text
func target(from *url.URL, location string) string {
	to, err := from.Parse(location)
	if location == "" || err != nil || to.Host == "" {
		return "an address it did not name"
	}
	return strconv.QuoteToASCII(to.Scheme + "://" + to.Host)
}
