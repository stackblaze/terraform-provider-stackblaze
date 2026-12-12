package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
)

func TestProviderMetadata(t *testing.T) {
	p := New("test")()
	var resp provider.MetadataResponse
	p.Metadata(context.Background(), provider.MetadataRequest{}, &resp)
	if resp.TypeName != "stackblaze" {
		t.Fatalf("expected type name %q, got %q", "stackblaze", resp.TypeName)
	}
	if resp.Version != "test" {
		t.Fatalf("expected version %q, got %q", "test", resp.Version)
	}
}

func TestProviderRegistersResources(t *testing.T) {
	p := New("test")()
	if got := len(p.Resources(context.Background())); got != 2 {
		t.Fatalf("expected 2 resources, got %d", got)
	}
}

func TestClientTrimsTrailingSlash(t *testing.T) {
	c := NewClient("https://api.example/", "sb_pat_x")
	if c.endpoint != "https://api.example" {
		t.Fatalf("trailing slash not trimmed: %q", c.endpoint)
	}
}

// The client sends the token as-is, whatever its prefix: new sb_pat_ tokens
// (base64url body, may contain "-" and "_") and legacy kbr_pat_ tokens.
func TestClientSendsTokenAsBearer(t *testing.T) {
	for _, token := range []string{"sb_pat_Xy-3_kQ9vLm-2pRt_8sZ4wNb1cD-eF6gH7jK0aB", "kbr_pat_x"} {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		}))
		if err := NewClient(srv.URL, token).Ping(); err != nil {
			srv.Close()
			t.Fatalf("%s: ping failed: %v", token, err)
		}
		srv.Close()
		if want := "Bearer " + token; got != want {
			t.Fatalf("Authorization = %q, want %q", got, want)
		}
	}
}

func TestIsNotFound(t *testing.T) {
	if !IsNotFound(&apiError{Status: 404, Body: "nope"}) {
		t.Fatal("expected 404 to be NotFound")
	}
	if IsNotFound(&apiError{Status: 500, Body: "boom"}) {
		t.Fatal("did not expect 500 to be NotFound")
	}
}

// The server's message is shown as text: quotes unescaped, lists joined.
func TestAPIErrorMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"statusCode":403,"message":"Infrastructure as Code is not enabled for project \"acme\". Enable it under Project Settings."}`: `HTTP 403: Infrastructure as Code is not enabled for project "acme". Enable it under Project Settings.`,
		`{"statusCode":400,"message":["image is required","web.replicaCount must be a number"]}`:                                      `HTTP 400: image is required; web.replicaCount must be a number`,
		`not json`: `HTTP 403: not json`,
	} {
		status := 403
		if strings.Contains(body, "400") {
			status = 400
		}
		if got := (&apiError{Status: status, Body: body}).Error(); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}
