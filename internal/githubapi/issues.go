package githubapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// IssueMiss says why an issue lookup produced no issue.
type IssueMiss int

const (
	IssueFound IssueMiss = iota
	// IssueNotFound means GitHub has no such issue (404) or it was deleted
	// (410). That answer is stable.
	IssueNotFound
	// IssueUnavailable means GitHub answered, but not with something usable:
	// a redirect (transferred issue, renamed repository), a 403 that is not a
	// rate limit, a legal block, or a body that does not decode. Retrying the
	// same request soon will not help, so callers remember it for a while
	// instead of failing.
	IssueUnavailable
)

// Issue is the part of a GitHub issue or pull request that callers use.
type Issue struct {
	// Title is untrusted text written by whoever opened the issue.
	Title     string
	IsPull    bool
	CreatedAt time.Time
}

// RateLimit is the primary rate limit state GitHub reported on a response.
type RateLimit struct {
	Remaining int
	ResetAt   time.Time
	// Known is false when the response carried no usable rate limit headers.
	Known bool
}

type IssueResult struct {
	// Issue is nil unless Miss is IssueFound.
	Issue *Issue
	Miss  IssueMiss
	Rate  RateLimit
}

// GetIssue looks up one issue or pull request. Both live under the issues
// endpoint; a pull request carries a pull_request key.
//
// A miss is reported in the result, not as an error. An error means the answer
// is unknown and worth retrying: transport failures, 5xx, bad credentials, and
// *RateLimitError when GitHub asks the caller to wait. Errors never contain
// response bodies, because they end up in Temporal workflow history.
func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (IssueResult, error) {
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/issues/%s",
		c.baseURL,
		url.PathEscape(owner),
		url.PathEscape(repo),
		strconv.Itoa(number),
	)
	resp, err := c.lookup(ctx, endpoint)
	if err != nil {
		return IssueResult{}, fmt.Errorf("requesting GitHub issue: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	result := IssueResult{Rate: rateLimitFromHeaders(resp.Header)}
	definite, err := classifyLookup("issue lookup", resp)
	if err != nil {
		return IssueResult{}, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		result.Miss = IssueNotFound
		return result, nil
	case !definite:
		result.Miss = IssueUnavailable
		return result, nil
	}

	var body struct {
		Title       string           `json:"title"`
		CreatedAt   time.Time        `json:"created_at"`
		PullRequest *json.RawMessage `json:"pull_request"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, lookupBodyLimit)).Decode(&body); err != nil {
		result.Miss = IssueUnavailable
		return result, nil //nolint:nilerr // an undecodable body is a miss, not a retryable failure
	}
	result.Issue = &Issue{
		Title:     body.Title,
		IsPull:    body.PullRequest != nil,
		CreatedAt: body.CreatedAt,
	}
	return result, nil
}

// RepositoryIsPublic reports whether GitHub confirms owner/repo is a public
// repository under exactly that name. It is the guard that keeps a token able
// to read private repositories from publishing their issue titles.
//
// false with a nil error is a definite "no": private, internal, missing,
// renamed or moved, or not visible to the token. An error means the answer is
// unknown and must not be read as "not public".
func (c *Client) RepositoryIsPublic(ctx context.Context, owner, repo string) (bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s", c.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	resp, err := c.lookup(ctx, endpoint)
	if err != nil {
		return false, fmt.Errorf("requesting GitHub repository: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	definite, err := classifyLookup("repository lookup", resp)
	if err != nil {
		return false, err
	}
	if !definite {
		return false, nil
	}

	var body struct {
		// A pointer, so a body with no "private" key is not read as public.
		Private  *bool  `json:"private"`
		FullName string `json:"full_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, lookupBodyLimit)).Decode(&body); err != nil {
		return false, fmt.Errorf("decoding GitHub repository response (request %s): %w",
			resp.Header.Get("X-GitHub-Request-Id"), err)
	}
	return body.Private != nil && !*body.Private &&
		strings.EqualFold(body.FullName, owner+"/"+repo), nil
}

func (c *Client) lookup(ctx context.Context, endpoint string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "SystemOfADownload")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return c.lookupClient.Do(req)
}

// classifyLookup sorts a lookup response into "has a body to decode" (true),
// "definitely nothing usable" (false), or an error worth retrying.
func classifyLookup(operation string, resp *http.Response) (definite bool, err error) {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}

	message := fmt.Sprintf("GitHub %s returned %s (request %s)",
		operation, resp.Status, resp.Header.Get("X-GitHub-Request-Id"))
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if rateLimitErr := rateLimitFromResponse(resp, message, string(body)); rateLimitErr != nil {
		return false, rateLimitErr
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return false, fmt.Errorf("%s: %w", message, ErrUnauthorized)
	}
	if resp.StatusCode >= 500 {
		return false, fmt.Errorf("%s", message)
	}
	return false, nil
}

// rateLimitFromResponse returns a RateLimitError when resp is GitHub asking
// the caller to wait, and nil otherwise.
//
// GitHub sends X-RateLimit-Reset on every response, so that header alone does
// not make a 403 a rate limit. Secondary (abuse) limits send Retry-After, which
// takes precedence per GitHub's guidance; the primary limit is exhausted when
// X-RateLimit-Remaining is 0. A secondary limit can also arrive with neither
// header; its body says "rate limit", and GitHub asks for a minute's wait.
// Any other 403 is a permission answer.
func rateLimitFromResponse(resp *http.Response, message, body string) *RateLimitError {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	if seconds, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64); err == nil {
		return &RateLimitError{
			ResetAt: time.Now().Add(time.Duration(seconds) * time.Second),
			Message: message,
		}
	}
	if rate := rateLimitFromHeaders(resp.Header); rate.Known && rate.Remaining == 0 {
		return &RateLimitError{ResetAt: rate.ResetAt, Message: message}
	}
	if resp.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(body), "rate limit") {
		return &RateLimitError{ResetAt: time.Now().Add(time.Minute), Message: message}
	}
	return nil
}

func rateLimitFromHeaders(header http.Header) RateLimit {
	remaining, err := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	if err != nil {
		return RateLimit{}
	}
	reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return RateLimit{}
	}
	return RateLimit{Remaining: remaining, ResetAt: time.Unix(reset, 0), Known: true}
}
