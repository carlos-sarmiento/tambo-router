package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWrapChecksTokenAndStripsAuthorization(t *testing.T) {
	var seen http.Header
	var calls int
	h := Middleware{Token: "secret"}.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		seen = r.Header.Clone()
	}))

	for _, tc := range []struct {
		name    string
		headers []string
		status  int
	}{
		{name: "missing", status: http.StatusUnauthorized},
		{name: "wrong", headers: []string{"Bearer nope"}, status: http.StatusUnauthorized},
		{name: "prefix only", headers: []string{"Bearer secre"}, status: http.StatusUnauthorized},
		{name: "longer", headers: []string{"Bearer secret2"}, status: http.StatusUnauthorized},
		{name: "not bearer", headers: []string{"Basic secret"}, status: http.StatusUnauthorized},
		{name: "duplicate headers", headers: []string{"Bearer secret", "Bearer other"}, status: http.StatusUnauthorized},
		{name: "right", headers: []string{"Bearer secret"}, status: http.StatusOK},
		{name: "right with padding", headers: []string{"Bearer  secret "}, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			for _, v := range tc.headers {
				req.Header.Add("Authorization", v)
			}
			req.Header.Set("X-Other", "kept")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.status {
				t.Fatalf("status=%d want=%d", rr.Code, tc.status)
			}
			if got := (Middleware{Token: "secret"}).Authorized(req); got != (tc.status == http.StatusOK) {
				t.Fatalf("Authorized=%v disagrees with Wrap status %d", got, tc.status)
			}
			if tc.status != http.StatusOK {
				if calls != 0 {
					t.Fatal("rejected request reached the handler")
				}
				return
			}
			if got := seen.Values("Authorization"); len(got) != 0 {
				t.Fatalf("Authorization reached the handler: %q", got)
			}
			if seen.Get("X-Other") != "kept" {
				t.Fatalf("other headers were dropped: %v", seen)
			}
			if req.Header.Get("Authorization") == "" {
				t.Fatal("caller's request header was mutated")
			}
		})
	}
}

func TestWrapWithoutTokenPassesAuthorizationThrough(t *testing.T) {
	var got string
	h := Middleware{}.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer backend-key")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != "Bearer backend-key" {
		t.Fatalf("Authorization = %q; without a Tambo token it is not Tambo's and must pass through", got)
	}
	if !(Middleware{}).Authorized(req) {
		t.Fatal("Authorized must be true when no token is configured")
	}
}
