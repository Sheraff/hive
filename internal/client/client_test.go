package client

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type jsonReply string

func (body jsonReply) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestJSONRequiresOneCompleteDocument(t *testing.T) {
	const one = `{"time":"2026-12-10T00:36:40Z"}`
	for _, tc := range []struct {
		body string
		want bool
	}{
		{one, true},
		{one + " \r\n\t ", true},
		{"", false},
		{one + `{"extra":"private"}`, false},
		{one + " trailing private text", false},
		{one + `{"incomplete":`, false},
		{`{"time":"private"}`, false},
		{`{"time":"private`, false},
	} {
		c := Client{http: &http.Client{Transport: jsonReply(tc.body)}}
		var reply struct{ Time time.Time }
		err := c.JSON(t.Context(), "GET", "/test", nil, &reply)
		if (err == nil) != tc.want || err != nil && strings.Contains(err.Error(), "private") || tc.want && reply.Time.IsZero() {
			t.Errorf("body %q got %v, want valid=%t", tc.body, err, tc.want)
		}
	}
}

func TestRefusalKeepsOnlyStructuredMessage(t *testing.T) {
	for _, body := range []string{"private", `{"error":"private"`, `{"detail":"private"}`, `{"error":"busy","detail":"private"}`} {
		err := refusal(&http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(body))})
		if strings.Contains(err.Error(), "private") || strings.Contains(body, "busy") != strings.Contains(err.Error(), "busy") {
			t.Errorf("unexpected diagnostic for %q: %v", body, err)
		}
	}
}
