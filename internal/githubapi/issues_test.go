package githubapi_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spongepowered/systemofadownload/internal/githubapi"
)

const secretBody = "SECRET-RESPONSE-BODY"

func TestClientGetIssue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		headers map[string]string
		body    string

		wantMiss      githubapi.IssueMiss
		wantIssue     *githubapi.Issue
		wantErr       bool
		wantRateLimit bool
		// wantUnauthorized is whether the error must wrap ErrUnauthorized.
		wantUnauthorized bool
	}{
		{
			name:   "issue",
			status: http.StatusOK,
			body:   `{"title":"Crash on sleep","created_at":"2015-10-01T12:00:00Z"}`,
			wantIssue: &githubapi.Issue{
				Title:     "Crash on sleep",
				CreatedAt: time.Date(2015, 10, 1, 12, 0, 0, 0, time.UTC),
			},
		},
		{
			name:   "pull request",
			status: http.StatusOK,
			body:   `{"title":"Fix it","created_at":"2020-01-02T03:04:05Z","pull_request":{"url":"x"}}`,
			wantIssue: &githubapi.Issue{
				Title:     "Fix it",
				IsPull:    true,
				CreatedAt: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC),
			},
		},
		{name: "not found", status: http.StatusNotFound, body: secretBody, wantMiss: githubapi.IssueNotFound},
		{name: "deleted", status: http.StatusGone, body: secretBody, wantMiss: githubapi.IssueNotFound},
		{
			// A transferred issue. Following it could read an unlisted repository.
			name:     "redirect is not followed",
			status:   http.StatusMovedPermanently,
			headers:  map[string]string{"Location": "/followed"},
			wantMiss: githubapi.IssueUnavailable,
		},
		{
			name:     "forbidden with budget left is not a rate limit",
			status:   http.StatusForbidden,
			headers:  map[string]string{"X-RateLimit-Remaining": "4000", "X-RateLimit-Reset": "2000000000"},
			body:     secretBody,
			wantMiss: githubapi.IssueUnavailable,
		},
		{name: "legal block", status: http.StatusUnavailableForLegalReasons, wantMiss: githubapi.IssueUnavailable},
		{name: "undecodable body", status: http.StatusOK, body: `<html>`, wantMiss: githubapi.IssueUnavailable},
		{
			name:     "oversized body",
			status:   http.StatusOK,
			body:     `{"title":"` + strings.Repeat("a", 2<<20) + `"}`,
			wantMiss: githubapi.IssueUnavailable,
		},
		{
			name:          "primary rate limit",
			status:        http.StatusForbidden,
			headers:       map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "2000000000"},
			body:          secretBody,
			wantErr:       true,
			wantRateLimit: true,
		},
		{
			name:          "secondary rate limit",
			status:        http.StatusTooManyRequests,
			headers:       map[string]string{"Retry-After": "60"},
			wantErr:       true,
			wantRateLimit: true,
		},
		{
			name:          "secondary rate limit named only in the body",
			status:        http.StatusForbidden,
			headers:       map[string]string{"X-RateLimit-Remaining": "10", "X-RateLimit-Reset": "2000000000"},
			body:          `{"message":"You have exceeded a secondary rate limit."}`,
			wantErr:       true,
			wantRateLimit: true,
		},
		{
			name:             "bad credentials",
			status:           http.StatusUnauthorized,
			body:             secretBody,
			wantErr:          true,
			wantUnauthorized: true,
		},
		{name: "server error", status: http.StatusBadGateway, body: secretBody, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var followed atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/followed" {
					followed.Store(true)
					_, _ = fmt.Fprint(w, `{"title":"wrong repository"}`)
					return
				}
				if r.URL.Path != "/repos/SpongePowered/Sponge/issues/182" {
					t.Errorf("path = %q", r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
					t.Errorf("Authorization = %q, want bearer token", got)
				}
				for key, value := range tt.headers {
					w.Header().Set(key, value)
				}
				w.Header().Set("X-GitHub-Request-Id", "REQ-1")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()

			client := githubapi.NewClientWithBaseURL(server.Client(), "test-token", server.URL)
			got, err := client.GetIssue(t.Context(), "SpongePowered", "Sponge", 182)

			if (err != nil) != tt.wantErr {
				t.Fatalf("GetIssue() error = %v, wantErr %v", err, tt.wantErr)
			}
			var rateLimitErr *githubapi.RateLimitError
			if isRateLimit := errors.As(err, &rateLimitErr); isRateLimit != tt.wantRateLimit {
				t.Errorf("error %v is a rate limit = %v, want %v", err, isRateLimit, tt.wantRateLimit)
			}
			if got := errors.Is(err, githubapi.ErrUnauthorized); got != tt.wantUnauthorized {
				t.Errorf("error %v is ErrUnauthorized = %v, want %v", err, got, tt.wantUnauthorized)
			}
			if err != nil {
				// Errors reach Temporal workflow history.
				if strings.Contains(err.Error(), secretBody) {
					t.Errorf("error leaks the response body: %v", err)
				}
				if !strings.Contains(err.Error(), "REQ-1") {
					t.Errorf("error lacks the request id: %v", err)
				}
				return
			}

			if followed.Load() {
				t.Error("redirect was followed")
			}
			if got.Miss != tt.wantMiss {
				t.Errorf("Miss = %v, want %v", got.Miss, tt.wantMiss)
			}
			switch {
			case tt.wantIssue == nil && got.Issue != nil:
				t.Errorf("Issue = %+v, want none", got.Issue)
			case tt.wantIssue != nil && got.Issue == nil:
				t.Errorf("Issue = nil, want %+v", tt.wantIssue)
			case tt.wantIssue != nil && *got.Issue != *tt.wantIssue:
				t.Errorf("Issue = %+v, want %+v", got.Issue, tt.wantIssue)
			}
		})
	}
}

func TestClientGetIssueReportsRateLimitBudget(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "499")
		w.Header().Set("X-RateLimit-Reset", "2000000000")
		_, _ = fmt.Fprint(w, `{"title":"t"}`)
	}))
	defer server.Close()

	got, err := githubapi.NewClientWithBaseURL(server.Client(), "", server.URL).
		GetIssue(t.Context(), "SpongePowered", "Sponge", 1)
	if err != nil {
		t.Fatal(err)
	}
	want := githubapi.RateLimit{Remaining: 499, ResetAt: time.Unix(2000000000, 0), Known: true}
	if got.Rate != want {
		t.Errorf("Rate = %+v, want %+v", got.Rate, want)
	}
}

func TestClientRepositoryIsPublic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		want    bool
		wantErr bool
		// wantUnauthorized is whether the error must wrap ErrUnauthorized.
		wantUnauthorized bool
	}{
		{name: "public", status: http.StatusOK, body: `{"private":false,"full_name":"SpongePowered/Sponge"}`, want: true},
		{name: "public, name differs only by case", status: http.StatusOK, body: `{"private":false,"full_name":"spongepowered/SPONGE"}`, want: true},
		{name: "private", status: http.StatusOK, body: `{"private":true,"full_name":"SpongePowered/Sponge"}`},
		// A plain bool would read a missing key as false, that is, as public.
		{name: "no private key", status: http.StatusOK, body: `{"full_name":"SpongePowered/Sponge"}`},
		{name: "null private", status: http.StatusOK, body: `{"private":null,"full_name":"SpongePowered/Sponge"}`},
		{name: "served under another name", status: http.StatusOK, body: `{"private":false,"full_name":"Someone/Else"}`},
		{name: "not visible to the token", status: http.StatusNotFound},
		{name: "renamed or moved", status: http.StatusMovedPermanently, headers: map[string]string{"Location": "/followed"}},
		{name: "forbidden with budget left", status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "10", "X-RateLimit-Reset": "2000000000"}},
		// Unknown answers must be errors, never "not public".
		{name: "undecodable body", status: http.StatusOK, body: `<html>`, wantErr: true},
		{name: "bad credentials", status: http.StatusUnauthorized, wantErr: true, wantUnauthorized: true},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true},
		{name: "rate limited", status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "2000000000"}, wantErr: true},
		{
			name:    "secondary rate limit named only in the body",
			status:  http.StatusForbidden,
			body:    `{"message":"You have exceeded a secondary rate limit."}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/followed" {
					_, _ = fmt.Fprint(w, `{"private":false,"full_name":"SpongePowered/Sponge"}`)
					return
				}
				if r.URL.Path != "/repos/SpongePowered/Sponge" {
					t.Errorf("path = %q", r.URL.Path)
				}
				for key, value := range tt.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()

			got, err := githubapi.NewClientWithBaseURL(server.Client(), "", server.URL).
				RepositoryIsPublic(t.Context(), "SpongePowered", "Sponge")
			if (err != nil) != tt.wantErr {
				t.Fatalf("RepositoryIsPublic() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got := errors.Is(err, githubapi.ErrUnauthorized); got != tt.wantUnauthorized {
				t.Errorf("error %v is ErrUnauthorized = %v, want %v", err, got, tt.wantUnauthorized)
			}
			if got != tt.want {
				t.Errorf("RepositoryIsPublic() = %v, want %v", got, tt.want)
			}
		})
	}
}
