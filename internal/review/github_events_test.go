package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// githubReviewsPage renders one GraphQL reviews page for pagination tests.
func githubReviewsPage(cursor string, hasNext bool, id string) string {
	return fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"reviews":{"nodes":[{"id":%q,"state":"APPROVED","submittedAt":"2026-01-01T00:00:00Z"}],"pageInfo":{"hasNextPage":%t,"endCursor":%q}}}}}}`,
		id, hasNext, cursor)
}

// githubThreadPage renders one GraphQL review-threads page for pagination
// tests.
func githubThreadPage(cursor string, hasNext bool, id int) string {
	return fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"t%d","comments":{"nodes":[{"databaseId":%d,"body":"x","createdAt":"2026-01-01T00:00:00Z","url":"u"}]}}],"pageInfo":{"hasNextPage":%t,"endCursor":%q}}}}}}`,
		id, id, hasNext, cursor)
}

// TestRunGhWithTimeoutRoundDeadlineBranch proves the abort mapping in
// runGhWithTimeout: a parent whose round deadline has already expired maps
// the failure to the round sentinel, while a parent canceled for another
// reason stays an ordinary fetch failure. Both cases fail before the gh
// binary is resolved, so the test needs no gh on PATH.
func TestRunGhWithTimeoutRoundDeadlineBranch(t *testing.T) {
	cases := []struct {
		name         string
		parent       func(t *testing.T) context.Context
		wantSentinel bool
		wantText     string
	}{
		{
			name: "expired round deadline is a round abort",
			parent: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), -time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			wantSentinel: true,
			wantText:     "aborted by round deadline",
		},
		{
			name: "canceled parent is an ordinary fetch failure",
			parent: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantSentinel: false,
			wantText:     "gh request canceled",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			// An empty PATH: the deadline branch must fire before the CLI is
			// ever resolved, so no gh binary is required.
			t.Setenv("PATH", t.TempDir())
			_, err := runGhWithTimeout(tt.parent(t), []string{"api", "graphql"}, 30*time.Second)
			if err == nil {
				t.Fatal("an aborted round request must fail")
			}
			if got := errors.Is(err, errRoundDeadline); got != tt.wantSentinel {
				t.Fatalf("errors.Is(err, errRoundDeadline) = %v, want %v (err=%v)", got, tt.wantSentinel, err)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.wantText)
			}
		})
	}
}

// TestGitHubBackendRunPreflightRoundDeadline proves the preflight in
// githubEventBackend.run: an already-expired round context is reported with
// the round sentinel before any gh invocation happens.
func TestGitHubBackendRunPreflightRoundDeadline(t *testing.T) {
	calls := 0
	backend := githubEventBackend{
		owner: "o", repo: "r", pr: 1,
		runGHFn: func(context.Context, []string, time.Duration) (string, error) {
			calls++
			return "must not run", nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), -time.Millisecond)
	defer cancel()
	_, err := backend.run(ctx, []string{"api", "graphql"})
	if calls != 0 {
		t.Fatalf("preflight fired, but the CLI seam was still called %d time(s)", calls)
	}
	if !errors.Is(err, errRoundDeadline) {
		t.Fatalf("error = %v, want the round deadline sentinel", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want it to carry context.DeadlineExceeded", err)
	}
}

// TestGitHubReviewsPaginationFailsClosed proves window mode refuses a reviews
// read that advertises more data without a usable, advancing cursor.
func TestGitHubReviewsPaginationFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		pages     []string
		wantError string
	}{
		{
			name:      "advertised next page without cursor",
			pages:     []string{githubReviewsPage("", true, "r1")},
			wantError: "endCursor is empty",
		},
		{
			name: "non-advancing cursor",
			pages: []string{
				githubReviewsPage("c1", true, "r1"),
				githubReviewsPage("c1", true, "r2"),
			},
			wantError: "did not advance",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := githubEventBackend{owner: "o", repo: "r", pr: 1, strictPagination: true}
			calls := 0
			backend.runGHFn = func(context.Context, []string, time.Duration) (string, error) {
				idx := min(calls, len(tc.pages)-1)
				calls++
				return tc.pages[idx], nil
			}
			if _, err := backend.reviews(context.Background()); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantError)
			}
		})
	}
}

// TestGitHubReviewsPaginationCapFailsClosed proves reaching the 50-page safety
// cap while more pages are advertised is an incomplete observation, not a
// partial success.
func TestGitHubReviewsPaginationCapFailsClosed(t *testing.T) {
	backend := githubEventBackend{owner: "o", repo: "r", pr: 1, strictPagination: true}
	calls := 0
	backend.runGHFn = func(context.Context, []string, time.Duration) (string, error) {
		page := calls
		calls++
		return githubReviewsPage(fmt.Sprintf("c%d", page), true, fmt.Sprintf("r%d", page)), nil
	}
	_, err := backend.reviews(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeded 50 pages") {
		t.Fatalf("error = %v, want an exceeded-pages error", err)
	}
	if calls != maxEventPages {
		t.Fatalf("gh calls = %d, want the %d-page cap", calls, maxEventPages)
	}
}

// TestGitHubThreadRootsPaginationFailsClosed proves the review-threads read
// applies the same strict cursor contract in window mode.
func TestGitHubThreadRootsPaginationFailsClosed(t *testing.T) {
	backend := githubEventBackend{owner: "o", repo: "r", pr: 1, strictPagination: true}
	backend.runGHFn = func(context.Context, []string, time.Duration) (string, error) {
		return githubThreadPage("", true, 1), nil
	}
	if _, err := backend.threadRoots(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "review threads pagination") {
		t.Fatalf("error = %v, want an incomplete review-threads error", err)
	}
}

// TestGitHubPaginationLegacyLenientRead proves all/any mode keeps the legacy
// behavior: a page that advertises more data without a cursor still returns
// the partial result instead of failing.
func TestGitHubPaginationLegacyLenientRead(t *testing.T) {
	backend := githubEventBackend{owner: "o", repo: "r", pr: 1}
	backend.runGHFn = func(context.Context, []string, time.Duration) (string, error) {
		return githubReviewsPage("", true, "r1"), nil
	}
	events, err := backend.reviews(context.Background())
	if err != nil {
		t.Fatalf("legacy read must not fail: %v", err)
	}
	if len(events) != 1 || events[0].ID != "r1" {
		t.Fatalf("events = %v, want the partial page", events)
	}
}
