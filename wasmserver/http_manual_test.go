package wasmserver

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"testing"
)

// http.Client follows the redirects itself, so cookies set on the way are kept
// and sent on the next hop.
func TestHTTPTransportManualKeepsRedirectCookies(t *testing.T) {
	defer func() { TestHost = nil }()
	var seen []NetRequest
	TestHost = func(op string, args []byte) []byte {
		var in NetRequest
		_ = json.Unmarshal(args, &in)
		seen = append(seen, in)
		if in.URL == "https://site.example/login" {
			return []byte(`{"result":{"status":302,"headers":{"location":"/home","set-cookie":"a=1, b=2"},"headerValues":{"set-cookie":["a=1","b=2"]},"body":""}}`)
		}
		return []byte(`{"result":{"status":200,"headers":{},"body":"in"}}`)
	}
	jar, _ := cookiejar.New(nil)
	response, err := (&http.Client{Transport: HTTPTransportManual, Jar: jar}).Get("https://site.example/login")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 || len(seen) != 2 {
		t.Fatalf("status %d after %d requests", response.StatusCode, len(seen))
	}
	if seen[0].Redirect != "manual" || seen[1].URL != "https://site.example/home" || seen[1].Headers["Cookie"] != "a=1; b=2" {
		t.Fatalf("sent %+v", seen)
	}
}
