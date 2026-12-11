package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	keystoreclient "github.com/brotherlogic/keystore/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/brotherlogic/githubcard/proto"
)

type recordingGetter struct {
	getCalls  int
	responses map[string]string
}

func (g *recordingGetter) Post(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected POST to %s", url)
}

func (g *recordingGetter) Patch(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PATCH to %s", url)
}

func (g *recordingGetter) Put(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PUT to %s", url)
}

func (g *recordingGetter) Delete(url string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected DELETE to %s", url)
}

func (g *recordingGetter) Get(ctx context.Context, url string) (*http.Response, error) {
	g.getCalls++
	if body, ok := g.responses[url]; ok {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
	return nil, fmt.Errorf("unexpected GET to %s", url)
}

func TestReadIssuesNoAPICallsWhenMapExceeds50(t *testing.T) {
	s := InitTest()
	s.GoServer.KSclient = *keystoreclient.GetTestClient(t.TempDir())
	getter := &recordingGetter{}
	s.getter = getter

	titleToIssue := make(map[string]string, 55)
	for i := 1; i <= 55; i++ {
		titleToIssue[fmt.Sprintf("Issue %d", i)] = fmt.Sprintf("repo1/%d", i)
	}

	ctx := context.Background()
	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		TitleToIssue:   titleToIssue,
	}
	if err := s.saveIssues(ctx, cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	got, err := s.readIssues(ctx)
	if err != nil {
		t.Fatalf("readIssues failed: %v", err)
	}
	if len(got.GetTitleToIssue()) != 55 {
		t.Errorf("expected 55 TitleToIssue entries, got %d", len(got.GetTitleToIssue()))
	}
	if getter.getCalls != 0 {
		t.Errorf("expected 0 GitHub GET calls in readIssues, got %d", getter.getCalls)
	}
}

func TestHardSyncPrunesTitleToIssueOffline(t *testing.T) {
	s := InitTest()
	s.GoServer.KSclient = *keystoreclient.GetTestClient(t.TempDir())
	getter := &recordingGetter{
		responses: map[string]string{
			"https://api.github.com/issues?state=open&filter=all&per_page=100": `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/10","title":"Open issue","body":"body","created_at":"2026-01-01T00:00:00Z"}]`,
		},
	}
	s.getter = getter

	ctx := context.Background()
	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues: []*pb.Issue{
			{Service: "repo1", Number: 10, Title: "Open issue", State: pb.Issue_OPEN},
			{Service: "repo1", Number: 11, Title: "Closed issue", State: pb.Issue_CLOSED},
		},
		TitleToIssue: map[string]string{
			"Open issue":    "repo1/10",
			"Closed issue":  "repo1/11",
			"Missing issue": "repo2/99",
		},
	}
	if err := s.saveIssues(ctx, cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	s.hardSync()

	if getter.getCalls != 1 {
		t.Errorf("expected exactly 1 GitHub GET call in hardSync, got %d", getter.getCalls)
	}

	got, err := s.readIssues(ctx)
	if err != nil {
		t.Fatalf("readIssues failed: %v", err)
	}
	if len(got.GetTitleToIssue()) != 1 {
		t.Fatalf("expected 1 TitleToIssue entry after hardSync, got %v", got.GetTitleToIssue())
	}
	if got.GetTitleToIssue()["Open issue"] != "repo1/10" {
		t.Errorf("expected Open issue -> repo1/10, got %q", got.GetTitleToIssue()["Open issue"])
	}
}

func TestPruneTitleToIssue(t *testing.T) {
	if pruneTitleToIssue(&pb.Config{}) {
		t.Errorf("expected false for empty/nil TitleToIssue")
	}

	cfg := &pb.Config{
		Issues: []*pb.Issue{
			{Service: "repo1", Number: 1, State: pb.Issue_OPEN},
			{Service: "repo1", Number: 2, State: pb.Issue_CLOSED},
			{Service: "repo1", Number: 0, State: pb.Issue_OPEN},
		},
		TitleToIssue: map[string]string{
			"open":      "repo1/1",
			"closed":    "repo1/2",
			"zero-num":  "repo1/0",
			"missing":   "repo2/99",
			"malformed": "malformed",
		},
	}

	if !pruneTitleToIssue(cfg) {
		t.Fatalf("expected pruneTitleToIssue to report changes")
	}
	if len(cfg.GetTitleToIssue()) != 1 {
		t.Fatalf("expected 1 remaining entry, got %v", cfg.GetTitleToIssue())
	}
	if cfg.GetTitleToIssue()["open"] != "repo1/1" {
		t.Errorf("expected open -> repo1/1, got %q", cfg.GetTitleToIssue()["open"])
	}
	if pruneTitleToIssue(cfg) {
		t.Errorf("expected second pruneTitleToIssue call to return false")
	}
}

type stubGetGetter struct {
	resp *http.Response
	err  error
}

func (g stubGetGetter) Post(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected POST to %s", url)
}

func (g stubGetGetter) Patch(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PATCH to %s", url)
}

func (g stubGetGetter) Put(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PUT to %s", url)
}

func (g stubGetGetter) Delete(url string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected DELETE to %s", url)
}

func (g stubGetGetter) Get(ctx context.Context, url string) (*http.Response, error) {
	return g.resp, g.err
}

func TestProdHTTPGetterGetContextAndHeaders(t *testing.T) {
	getter := prodHTTPGetter{accessToken: "secret-token"}
	if got := getter.getClient().Timeout; got != httpClientTimeout {
		t.Fatalf("expected HTTP client timeout %v, got %v", httpClientTimeout, got)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("expected Accept header application/vnd.github+json, got %q", got)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "brotherlogic" || pass != "secret-token" {
			t.Errorf("unexpected BasicAuth: ok=%v user=%q pass=%q", ok, user, pass)
		}

		if r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	resp, err := getter.Get(context.Background(), server.URL+"/ok")
	if err != nil {
		t.Fatalf("expected normal GET to succeed, got %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("failed reading response body: %v", err)
	}
	if string(body) != `{"ok":true}` {
		t.Errorf("unexpected body %q", string(body))
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if resp, err := getter.Get(canceledCtx, server.URL+"/ok"); !errors.Is(err, context.Canceled) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer deadlineCancel()
	if resp, err := getter.Get(deadlineCtx, server.URL+"/slow"); !errors.Is(err, context.DeadlineExceeded) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	if resp, err := getter.Get(context.Background(), "://bad-url"); err == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("expected error for invalid URL, got nil")
	}
}

func TestVisitURLWithHeadersRateLimitsAndErrors(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	type serverReply struct {
		statusCode int
		headers    http.Header
		body       string
	}

	var currentReply serverReply
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		for k, vals := range currentReply.headers {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(currentReply.statusCode)
		_, _ = w.Write([]byte(currentReply.body))
	}))
	defer server.Close()

	s := Init()
	s.getter = prodHTTPGetter{accessToken: "tok"}
	s.nowFn = func() time.Time { return fixedNow }

	rateLimitCases := []struct {
		name         string
		reply        serverReply
		wantStatus   int
		wantHasReset bool
		wantResetAt  time.Time
	}{
		{
			name: "429 Retry-After delta seconds",
			reply: serverReply{
				statusCode: http.StatusTooManyRequests,
				headers:    http.Header{"Retry-After": []string{"90"}},
				body:       `{"message":"rate limit"}`,
			},
			wantStatus:   http.StatusTooManyRequests,
			wantHasReset: true,
			wantResetAt:  fixedNow.Add(90 * time.Second),
		},
		{
			name: "429 Retry-After HTTP-date",
			reply: serverReply{
				statusCode: http.StatusTooManyRequests,
				headers:    http.Header{"Retry-After": []string{fixedNow.Add(120 * time.Second).UTC().Format(http.TimeFormat)}},
				body:       `{"message":"too many requests"}`,
			},
			wantStatus:   http.StatusTooManyRequests,
			wantHasReset: true,
			wantResetAt:  fixedNow.Add(120 * time.Second),
		},
		{
			name: "403 X-RateLimit-Remaining 0 and X-RateLimit-Reset",
			reply: serverReply{
				statusCode: http.StatusForbidden,
				headers: http.Header{
					"X-Ratelimit-Remaining": []string{"0"},
					"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(300*time.Second).Unix(), 10)},
				},
				body: `{"message":"API rate limit exceeded"}`,
			},
			wantStatus:   http.StatusForbidden,
			wantHasReset: true,
			wantResetAt:  fixedNow.Add(300 * time.Second),
		},
		{
			name: "403 rate limit body without reset headers",
			reply: serverReply{
				statusCode: http.StatusForbidden,
				body:       `{"message":"API rate limit exceeded"}`,
			},
			wantStatus:   http.StatusForbidden,
			wantHasReset: false,
		},
		{
			name: "403 rate limit body with past X-RateLimit-Reset",
			reply: serverReply{
				statusCode: http.StatusForbidden,
				headers: http.Header{
					"X-Ratelimit-Remaining": []string{"0"},
					"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(-60*time.Second).Unix(), 10)},
				},
				body: `{"message":"API rate limit exceeded"}`,
			},
			wantStatus:   http.StatusForbidden,
			wantHasReset: false,
		},
	}

	for _, tc := range rateLimitCases {
		t.Run(tc.name, func(t *testing.T) {
			if !s.rateLimitUntil.IsZero() {
				t.Fatalf("expected zero rateLimitUntil before call, got %v", s.rateLimitUntil)
			}
			currentReply = tc.reply

			body, hdrs, err := s.visitURLWithHeaders(context.Background(), server.URL)
			if err == nil {
				t.Fatalf("expected *rateLimitError, got nil")
			}
			var rlErr *rateLimitError
			if !errors.As(err, &rlErr) {
				t.Fatalf("expected *rateLimitError, got %T: %v", err, err)
			}
			if rlErr.StatusCode != tc.wantStatus {
				t.Errorf("expected StatusCode %d, got %d", tc.wantStatus, rlErr.StatusCode)
			}
			if rlErr.HasReset != tc.wantHasReset {
				t.Errorf("expected HasReset=%v, got %v", tc.wantHasReset, rlErr.HasReset)
			}
			if tc.wantHasReset {
				if !rlErr.ResetAt.Equal(tc.wantResetAt) {
					t.Errorf("expected ResetAt %v, got %v", tc.wantResetAt, rlErr.ResetAt)
				}
			} else if !rlErr.ResetAt.IsZero() {
				t.Errorf("expected zero ResetAt when HasReset=false, got %v", rlErr.ResetAt)
			}
			if body != tc.reply.body {
				t.Errorf("expected body %q, got %q", tc.reply.body, body)
			}
			if hdrs == nil {
				t.Errorf("expected non-nil headers")
			}
			if !s.rateLimitUntil.IsZero() {
				t.Errorf("expected visitURLWithHeaders not to mutate rateLimitUntil, got %v", s.rateLimitUntil)
			}
			if _, limited := s.isRateLimited(); limited {
				t.Errorf("expected isRateLimited() to remain false")
			}
		})
	}

	t.Run("403 permission error is not rateLimitError", func(t *testing.T) {
		currentReply = serverReply{
			statusCode: http.StatusForbidden,
			body:       `{"message":"Resource not accessible by integration"}`,
		}
		_, _, err := s.visitURLWithHeaders(context.Background(), server.URL)
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		var rlErr *rateLimitError
		if errors.As(err, &rlErr) {
			t.Fatalf("did not expect *rateLimitError for permission 403, got %+v", rlErr)
		}
	})

	t.Run("404 returns codes.NotFound", func(t *testing.T) {
		currentReply = serverReply{
			statusCode: http.StatusNotFound,
			body:       `{"message":"Not Found"}`,
		}
		_, _, err := s.visitURLWithHeaders(context.Background(), server.URL)
		if status.Code(err) != codes.NotFound {
			t.Fatalf("expected codes.NotFound, got %v", err)
		}
	})

	t.Run("500 returns regular error", func(t *testing.T) {
		currentReply = serverReply{
			statusCode: http.StatusInternalServerError,
			body:       `internal error`,
		}
		_, _, err := s.visitURLWithHeaders(context.Background(), server.URL)
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if status.Code(err) == codes.NotFound {
			t.Fatalf("did not expect codes.NotFound")
		}
		var rlErr *rateLimitError
		if errors.As(err, &rlErr) {
			t.Fatalf("did not expect *rateLimitError")
		}
	})

	t.Run("visitURLWithHeaders ignores existing rateLimitUntil", func(t *testing.T) {
		existingUntil := fixedNow.Add(5 * time.Minute)
		s.setRateLimitUntil(existingUntil)
		beforeCount := requestCount

		currentReply = serverReply{
			statusCode: http.StatusTooManyRequests,
			headers:    http.Header{"Retry-After": []string{"600"}},
			body:       `rate limited`,
		}
		_, _, err := s.visitURLWithHeaders(context.Background(), server.URL)
		var rlErr *rateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *rateLimitError, got %v", err)
		}
		if requestCount != beforeCount+1 {
			t.Errorf("expected GET to execute despite active rateLimitUntil; count before=%d after=%d", beforeCount, requestCount)
		}
		if !s.rateLimitUntil.Equal(existingUntil) {
			t.Errorf("expected rateLimitUntil to remain %v, got %v", existingUntil, s.rateLimitUntil)
		}
	})
}

func TestVisitURLPreservesHasLinkBehavior(t *testing.T) {
	var sendLink bool
	var statusCode int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sendLink {
			w.Header().Set("Link", `<https://api.github.com/issues?page=2>; rel="next"`)
		}
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	s := Init()
	s.getter = prodHTTPGetter{accessToken: "tok"}

	sendLink = true
	statusCode = http.StatusOK
	body, hasLink, err := s.visitURL(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if !hasLink {
		t.Errorf("expected hasLink=true when Link header present")
	}
	if body != `[]` {
		t.Errorf("expected body [], got %q", body)
	}

	sendLink = false
	body, hasLink, err = s.visitURL(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if hasLink {
		t.Errorf("expected hasLink=false when Link header absent")
	}
	if body != `[]` {
		t.Errorf("expected body [], got %q", body)
	}

	sendLink = true
	statusCode = http.StatusInternalServerError
	_, hasLink, err = s.visitURL(context.Background(), server.URL)
	if err == nil {
		t.Fatalf("expected error on 500")
	}
	if hasLink {
		t.Errorf("expected hasLink=false on error")
	}

	// Nil resp.Body with StatusCode 0 (testFileGetter compatibility) and nil response guard
	s.getter = stubGetGetter{resp: &http.Response{StatusCode: 0, Body: nil}}
	body, _, err = s.visitURLWithHeaders(context.Background(), "http://example.invalid")
	if err != nil || body != "" {
		t.Errorf("expected empty body and nil error for StatusCode 0 with nil Body, got body=%q err=%v", body, err)
	}

	s.getter = stubGetGetter{resp: nil, err: nil}
	if _, _, err := s.visitURLWithHeaders(context.Background(), "http://example.invalid"); err == nil {
		t.Errorf("expected error for nil response, got nil")
	}
}

func TestSaveIssuesReturnsErrorWhenExternalIPMissing(t *testing.T) {
	s := InitTest()
	s.GoServer.KSclient = *keystoreclient.GetTestClient(t.TempDir())

	err := s.saveIssues(context.Background(), &pb.Config{ExternalIP: ""})
	if err == nil {
		t.Fatalf("expected error when ExternalIP is empty, got nil")
	}
	if !strings.Contains(err.Error(), "external IP") {
		t.Errorf("expected descriptive external IP error, got %v", err)
	}
}

func TestGetIssueLocalValidOpenAndClosed(t *testing.T) {
	tests := []struct {
		name      string
		number    int
		payload   string
		wantTitle string
		wantBody  string
		wantState pb.Issue_IssueState
	}{
		{
			name:      "open issue with body",
			number:    42,
			payload:   `{"title":"Open Title","body":"Open Body","state":"open"}`,
			wantTitle: "Open Title",
			wantBody:  "Open Body",
			wantState: pb.Issue_OPEN,
		},
		{
			name:      "closed issue with body",
			number:    43,
			payload:   `{"title":"Closed Title","body":"Closed Body","state":"closed"}`,
			wantTitle: "Closed Title",
			wantBody:  "Closed Body",
			wantState: pb.Issue_CLOSED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			url := fmt.Sprintf("https://api.github.com/repos/brotherlogic/repo1/issues/%d", tc.number)
			s.getter = &recordingGetter{
				responses: map[string]string{url: tc.payload},
			}

			got, err := s.GetIssueLocal(context.Background(), "brotherlogic", "repo1", tc.number)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.GetNumber() != int32(tc.number) {
				t.Errorf("got number %d, want %d", got.GetNumber(), tc.number)
			}
			if got.GetService() != "repo1" {
				t.Errorf("got service %q, want %q", got.GetService(), "repo1")
			}
			if got.GetTitle() != tc.wantTitle {
				t.Errorf("got title %q, want %q", got.GetTitle(), tc.wantTitle)
			}
			if got.GetBody() != tc.wantBody {
				t.Errorf("got body %q, want %q", got.GetBody(), tc.wantBody)
			}
			if got.GetState() != tc.wantState {
				t.Errorf("got state %v, want %v", got.GetState(), tc.wantState)
			}
		})
	}
}

func TestGetIssueLocalNullOrOmittedBody(t *testing.T) {
	tests := []struct {
		name      string
		number    int
		payload   string
		wantTitle string
		wantState pb.Issue_IssueState
	}{
		{
			name:      "null body",
			number:    51,
			payload:   `{"title":"Null Body","body":null,"state":"open"}`,
			wantTitle: "Null Body",
			wantState: pb.Issue_OPEN,
		},
		{
			name:      "omitted body",
			number:    52,
			payload:   `{"title":"Omitted Body","state":"closed"}`,
			wantTitle: "Omitted Body",
			wantState: pb.Issue_CLOSED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			url := fmt.Sprintf("https://api.github.com/repos/brotherlogic/repo1/issues/%d", tc.number)
			s.getter = &recordingGetter{
				responses: map[string]string{url: tc.payload},
			}

			got, err := s.GetIssueLocal(context.Background(), "brotherlogic", "repo1", tc.number)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.GetBody() != "" {
				t.Errorf("expected empty body, got %q", got.GetBody())
			}
			if got.GetTitle() != tc.wantTitle {
				t.Errorf("got title %q, want %q", got.GetTitle(), tc.wantTitle)
			}
			if got.GetState() != tc.wantState {
				t.Errorf("got state %v, want %v", got.GetState(), tc.wantState)
			}
		})
	}
}

func TestGetIssueLocalMissingOrEmptyTitle(t *testing.T) {
	tests := []struct {
		name      string
		number    int
		payload   string
		wantState pb.Issue_IssueState
	}{
		{
			name:      "omitted title",
			number:    61,
			payload:   `{"body":"Some body","state":"open"}`,
			wantState: pb.Issue_OPEN,
		},
		{
			name:      "empty title",
			number:    62,
			payload:   `{"title":"","body":"Some body","state":"closed"}`,
			wantState: pb.Issue_CLOSED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			url := fmt.Sprintf("https://api.github.com/repos/brotherlogic/repo1/issues/%d", tc.number)
			s.getter = &recordingGetter{
				responses: map[string]string{url: tc.payload},
			}

			got, err := s.GetIssueLocal(context.Background(), "brotherlogic", "repo1", tc.number)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.GetTitle() != "" {
				t.Errorf("expected empty title, got %q", got.GetTitle())
			}
			if got.GetBody() != "Some body" {
				t.Errorf("got body %q, want %q", got.GetBody(), "Some body")
			}
			if got.GetState() != tc.wantState {
				t.Errorf("got state %v, want %v", got.GetState(), tc.wantState)
			}
		})
	}
}

func TestGetIssueLocalInvalidResponsesReturnError(t *testing.T) {
	tests := []struct {
		name    string
		number  int
		payload string
	}{
		{
			name:    "malformed json",
			number:  71,
			payload: `{not valid json`,
		},
		{
			name:    "missing state",
			number:  72,
			payload: `{"title":"No State","body":"text"}`,
		},
		{
			name:    "empty state",
			number:  73,
			payload: `{"title":"Empty State","body":"text","state":""}`,
		},
		{
			name:    "unrecognized state",
			number:  74,
			payload: `{"title":"Bad State","body":"text","state":"unknown"}`,
		},
		{
			name:    "json null document",
			number:  75,
			payload: `null`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			url := fmt.Sprintf("https://api.github.com/repos/brotherlogic/repo1/issues/%d", tc.number)
			s.getter = &recordingGetter{
				responses: map[string]string{url: tc.payload},
			}

			got, err := s.GetIssueLocal(context.Background(), "brotherlogic", "repo1", tc.number)
			if err == nil {
				t.Fatalf("expected error for %s, got issue %+v", tc.name, got)
			}
		})
	}
}

func newHardSyncTestBridge(t *testing.T, fixedNow time.Time, getter httpGetter) *GithubBridge {
	t.Helper()
	s := InitTest()
	s.GoServer.KSclient = *keystoreclient.GetTestClient(t.TempDir())
	s.nowFn = func() time.Time { return fixedNow }
	s.getter = getter
	return s
}

func readRawConfig(t *testing.T, s *GithubBridge) *pb.Config {
	t.Helper()
	data, _, err := s.GoServer.KSclient.Read(context.Background(), CONFIG, &pb.Config{})
	if err != nil {
		t.Fatalf("KSclient.Read failed: %v", err)
	}
	return data.(*pb.Config)
}

func assertConfigMatches(t *testing.T, got, want *pb.Config) {
	t.Helper()
	if got.GetExternalIP() != want.GetExternalIP() {
		t.Fatalf("ExternalIP mismatch: got %q, want %q", got.GetExternalIP(), want.GetExternalIP())
	}
	if !reflect.DeepEqual(got.GetJobsOfInterest(), want.GetJobsOfInterest()) {
		t.Fatalf("JobsOfInterest mismatch: got %v, want %v", got.GetJobsOfInterest(), want.GetJobsOfInterest())
	}
	if !reflect.DeepEqual(got.GetTitleToIssue(), want.GetTitleToIssue()) {
		t.Fatalf("TitleToIssue mismatch: got %v, want %v", got.GetTitleToIssue(), want.GetTitleToIssue())
	}
	if len(got.GetIssues()) != len(want.GetIssues()) {
		t.Fatalf("Issues length mismatch: got %d, want %d", len(got.GetIssues()), len(want.GetIssues()))
	}
	for i := range want.GetIssues() {
		g := got.GetIssues()[i]
		w := want.GetIssues()[i]
		if g.GetService() != w.GetService() ||
			g.GetNumber() != w.GetNumber() ||
			g.GetTitle() != w.GetTitle() ||
			g.GetBody() != w.GetBody() ||
			g.GetState() != w.GetState() ||
			g.GetDateAdded() != w.GetDateAdded() ||
			g.GetUid() != w.GetUid() {
			t.Fatalf("Issue[%d] mismatch:\n got: %+v\nwant: %+v", i, g, w)
		}
	}
}

func makeOpenIssuesJSON(issues []*pb.Issue, createdAt string) string {
	type item struct {
		URL       string `json:"url"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
	}
	items := make([]item, 0, len(issues))
	for _, is := range issues {
		items = append(items, item{
			URL:       fmt.Sprintf("https://api.github.com/repos/brotherlogic/%s/issues/%d", is.GetService(), is.GetNumber()),
			Title:     is.GetTitle(),
			Body:      is.GetBody(),
			CreatedAt: createdAt,
		})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestRateLimitDelay(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s := InitTest()
	s.nowFn = func() time.Time { return fixedNow }

	cases := []struct {
		name string
		err  *rateLimitError
		want time.Duration
	}{
		{
			name: "nil error falls back to 5m",
			err:  nil,
			want: 5 * time.Minute,
		},
		{
			name: "missing reset falls back to 5m",
			err:  &rateLimitError{HasReset: false, StatusCode: http.StatusForbidden},
			want: 5 * time.Minute,
		},
		{
			name: "past reset falls back to 5m",
			err:  &rateLimitError{HasReset: true, ResetAt: fixedNow.Add(-10 * time.Second)},
			want: 5 * time.Minute,
		},
		{
			name: "reset equal to now falls back to 5m",
			err:  &rateLimitError{HasReset: true, ResetAt: fixedNow},
			want: 5 * time.Minute,
		},
		{
			name: "future reset adds 5s safety buffer",
			err:  &rateLimitError{HasReset: true, ResetAt: fixedNow.Add(42 * time.Second)},
			want: 47 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.rateLimitDelay(tc.err); got != tc.want {
				t.Errorf("rateLimitDelay() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHardSyncSteadyStateMultiPage(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const (
		page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
		page2URL = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"
		page3URL = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=3"
	)

	var allIssues []*pb.Issue
	for i := 1; i <= 250; i++ {
		allIssues = append(allIssues, &pb.Issue{
			Service:   "repo1",
			Number:    int32(i),
			Title:     fmt.Sprintf("Issue %d", i),
			Body:      fmt.Sprintf("Body %d", i),
			State:     pb.Issue_OPEN,
			DateAdded: fixedNow.Add(-time.Hour).Unix(),
			Uid:       int64(1000 + i),
		})
	}

	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1URL: {
				headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2URL)}},
				body:    makeOpenIssuesJSON(allIssues[:100], "2026-12-10T11:00:00Z"),
			},
			page2URL: {
				headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page3URL)}},
				body:    makeOpenIssuesJSON(allIssues[100:200], "2026-12-10T11:00:00Z"),
			},
			page3URL: {
				body: makeOpenIssuesJSON(allIssues[200:], "2026-12-10T11:00:00Z"),
			},
		},
	}

	s := newHardSyncTestBridge(t, fixedNow, getter)
	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues:         allIssues,
	}
	if err := s.saveIssues(context.Background(), cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	delay := s.hardSync()
	if delay != time.Hour {
		t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
	}
	if len(getter.urls) != 3 {
		t.Fatalf("expected exactly 3 GET calls (0 GetIssueLocal calls), got %d: %v", len(getter.urls), getter.urls)
	}
}

func TestHardSyncReconciliationNewIssuesAndPrune(t *testing.T) {
	fixedNow := time.Now().UTC().Truncate(time.Second)
	const page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	createdParsed := fixedNow.Add(-90 * time.Minute)
	createdAt := createdParsed.Format(time.RFC3339)

	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1URL: {
				body: makeOpenIssuesJSON([]*pb.Issue{
					{Service: "repo1", Number: 1, Title: "Existing open", Body: "body1"},
					{Service: "repo1", Number: 3, Title: "Brand new open", Body: "body3"},
				}, createdAt),
			},
		},
	}

	s := newHardSyncTestBridge(t, fixedNow, getter)
	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues: []*pb.Issue{
			{Service: "repo1", Number: 1, Title: "Existing open", State: pb.Issue_OPEN, DateAdded: fixedNow.Add(-2 * time.Hour).Unix(), Uid: 111},
			{Service: "repo1", Number: 2, Title: "Recent closed", State: pb.Issue_CLOSED, DateAdded: fixedNow.Add(-time.Hour).Unix(), Uid: 222},
		},
		TitleToIssue: map[string]string{
			"Existing open": "repo1/1",
			"Recent closed": "repo1/2",
			"Stale":         "repo2/99",
		},
	}
	if err := s.saveIssues(context.Background(), cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	delay := s.hardSync()
	if delay != time.Hour {
		t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
	}

	got := readRawConfig(t, s)
	if len(got.GetIssues()) != 3 {
		t.Fatalf("expected 3 issues, got %d: %+v", len(got.GetIssues()), got.GetIssues())
	}
	if got.GetIssues()[0].GetDateAdded() != fixedNow.Add(-2*time.Hour).Unix() {
		t.Errorf("existing issue DateAdded changed unexpectedly: got %d", got.GetIssues()[0].GetDateAdded())
	}
	newIssue := got.GetIssues()[2]
	if newIssue.GetService() != "repo1" || newIssue.GetNumber() != 3 {
		t.Errorf("unexpected appended issue: %+v", newIssue)
	}
	if newIssue.GetUid() != fixedNow.UnixNano() {
		t.Errorf("new issue Uid = %d, want %d", newIssue.GetUid(), fixedNow.UnixNano())
	}
	if newIssue.GetDateAdded() != createdParsed.Unix() {
		t.Errorf("new issue DateAdded = %d, want %d", newIssue.GetDateAdded(), createdParsed.Unix())
	}
	if !reflect.DeepEqual(got.GetTitleToIssue(), map[string]string{"Existing open": "repo1/1"}) {
		t.Errorf("unexpected pruned TitleToIssue: %v", got.GetTitleToIssue())
	}
}

func TestHardSyncRateLimitAbortsAtomicallyAndDefers(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const (
		page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
		page2URL = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"
		page3URL = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=3"
	)

	cases := []struct {
		name         string
		responses    map[string]stubPageResponse
		wantDelay    time.Duration
		wantURLCount int
	}{
		{
			name: "rate limit on page 1 with future X-RateLimit-Reset",
			responses: map[string]stubPageResponse{
				page1URL: {
					statusCode: http.StatusForbidden,
					headers: http.Header{
						"X-Ratelimit-Remaining": []string{"0"},
						"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(90*time.Second).Unix(), 10)},
					},
					body: `{"message":"API rate limit exceeded"}`,
				},
			},
			wantDelay:    95 * time.Second,
			wantURLCount: 1,
		},
		{
			name: "rate limit mid-pagination on page 2 of 3",
			responses: map[string]stubPageResponse{
				page1URL: {
					headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2URL)}},
					body:    makeOpenIssuesJSON([]*pb.Issue{{Service: "repo1", Number: 100, Title: "New"}}, "2026-12-10T11:00:00Z"),
				},
				page2URL: {
					statusCode: http.StatusTooManyRequests,
					headers:    http.Header{"Retry-After": []string{"120"}},
					body:       `{"message":"rate limit"}`,
				},
				page3URL: {
					body: `[]`,
				},
			},
			wantDelay:    125 * time.Second,
			wantURLCount: 2,
		},
		{
			name: "rate limit during missing issue verification discards all mutations",
			responses: map[string]stubPageResponse{
				page1URL: {
					body: makeOpenIssuesJSON([]*pb.Issue{{Service: "repo1", Number: 100, Title: "New open"}}, "2026-12-10T11:00:00Z"),
				},
				"https://api.github.com/repos/brotherlogic/repo1/issues/10": {
					statusCode: http.StatusNotFound,
					body:       `{"message":"Not Found"}`,
				},
				"https://api.github.com/repos/brotherlogic/repo1/issues/11": {
					statusCode: http.StatusForbidden,
					headers: http.Header{
						"X-Ratelimit-Remaining": []string{"0"},
						"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(60*time.Second).Unix(), 10)},
					},
					body: `{"message":"API rate limit exceeded"}`,
				},
				"https://api.github.com/repos/brotherlogic/repo1/issues/12": {
					body: `{"title":"Should not be called","state":"closed"}`,
				},
			},
			wantDelay:    65 * time.Second,
			wantURLCount: 3, // page1 + issue 10 + issue 11 (must not call issue 12)
		},
		{
			name: "rate limit without reset headers falls back to 5m",
			responses: map[string]stubPageResponse{
				page1URL: {
					statusCode: http.StatusForbidden,
					body:       `{"message":"API rate limit exceeded"}`,
				},
			},
			wantDelay:    5 * time.Minute,
			wantURLCount: 1,
		},
		{
			name: "rate limit with past reset header falls back to 5m",
			responses: map[string]stubPageResponse{
				page1URL: {
					statusCode: http.StatusForbidden,
					headers: http.Header{
						"X-Ratelimit-Remaining": []string{"0"},
						"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(-30*time.Second).Unix(), 10)},
					},
					body: `{"message":"API rate limit exceeded"}`,
				},
			},
			wantDelay:    5 * time.Minute,
			wantURLCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getter := &paginatedTestGetter{responses: tc.responses}
			s := newHardSyncTestBridge(t, fixedNow, getter)

			initialCfg := &pb.Config{
				ExternalIP:     "1.2.3.4",
				JobsOfInterest: []string{"repo1"},
				Issues: []*pb.Issue{
					{Service: "repo1", Number: 10, Title: "Missing 10", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 10},
					{Service: "repo1", Number: 11, Title: "Missing 11", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 11},
					{Service: "repo1", Number: 12, Title: "Missing 12", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 12},
				},
				TitleToIssue: map[string]string{
					"Missing 10": "repo1/10",
					"Missing 11": "repo1/11",
					"Missing 12": "repo1/12",
				},
			}
			if err := s.saveIssues(context.Background(), initialCfg); err != nil {
				t.Fatalf("saveIssues failed: %v", err)
			}
			before := readRawConfig(t, s)

			delay := s.hardSync()
			if delay != tc.wantDelay {
				t.Errorf("hardSync() delay = %v, want %v", delay, tc.wantDelay)
			}
			if len(getter.urls) != tc.wantURLCount {
				t.Errorf("GET call count = %d, want %d (urls=%v)", len(getter.urls), tc.wantURLCount, getter.urls)
			}
			if !s.rateLimitUntil.IsZero() {
				t.Errorf("expected hardSync not to mutate b.rateLimitUntil, got %v", s.rateLimitUntil)
			}
			assertConfigMatches(t, readRawConfig(t, s), before)
		})
	}
}

func TestHardSyncGetIssuesNonRateLimitErrorsAbortAtomically(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const (
		page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
		page2URL = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"
	)

	cases := []struct {
		name      string
		responses map[string]stubPageResponse
	}{
		{
			name: "500 on page 1",
			responses: map[string]stubPageResponse{
				page1URL: {statusCode: http.StatusInternalServerError, body: "boom"},
			},
		},
		{
			name: "network error on page 1",
			responses: map[string]stubPageResponse{
				page1URL: {err: errors.New("connection reset")},
			},
		},
		{
			name: "malformed JSON on page 1",
			responses: map[string]stubPageResponse{
				page1URL: {body: "{not json"},
			},
		},
		{
			name: "500 mid-pagination on page 2",
			responses: map[string]stubPageResponse{
				page1URL: {
					headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2URL)}},
					body:    makeOpenIssuesJSON([]*pb.Issue{{Service: "repo1", Number: 99, Title: "New"}}, "2026-12-10T11:00:00Z"),
				},
				page2URL: {statusCode: http.StatusBadGateway, body: "bad gateway"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getter := &paginatedTestGetter{responses: tc.responses}
			s := newHardSyncTestBridge(t, fixedNow, getter)
			cfg := &pb.Config{
				ExternalIP:     "1.2.3.4",
				JobsOfInterest: []string{"repo1"},
				Issues: []*pb.Issue{
					{Service: "repo1", Number: 10, Title: "Existing", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 10},
				},
				TitleToIssue: map[string]string{"Existing": "repo1/10"},
			}
			if err := s.saveIssues(context.Background(), cfg); err != nil {
				t.Fatalf("saveIssues failed: %v", err)
			}
			before := readRawConfig(t, s)

			delay := s.hardSync()
			if delay != time.Hour {
				t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
			}
			assertConfigMatches(t, readRawConfig(t, s), before)
		})
	}
}

func TestHardSyncMissingTrackedIssueVerification(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"

	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1URL: {body: `[]`},
			"https://api.github.com/repos/brotherlogic/repo1/issues/10": {
				body: `{"title":"Closed remotely","body":"b","state":"closed"}`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/11": {
				statusCode: http.StatusNotFound,
				body:       `{"message":"Not Found"}`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/12": {
				body: `{"title":"Still open","body":"b","state":"open"}`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/13": {
				statusCode: http.StatusInternalServerError,
				body:       `server error`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/14": {
				err: errors.New("dial timeout"),
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/15": {
				statusCode: http.StatusForbidden,
				body:       `{"message":"Resource not accessible by integration"}`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/16": {
				body: `{bad json`,
			},
			"https://api.github.com/repos/brotherlogic/repo1/issues/17": {
				body: `{"title":"Closed after errors","body":"b","state":"closed"}`,
			},
		},
	}

	s := newHardSyncTestBridge(t, fixedNow, getter)
	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues: []*pb.Issue{
			{Service: "repo1", Number: 10, Title: "I10", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 10},
			{Service: "repo1", Number: 11, Title: "I11", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 11},
			{Service: "repo1", Number: 12, Title: "I12", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 12},
			{Service: "repo1", Number: 13, Title: "I13", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 13},
			{Service: "repo1", Number: 14, Title: "I14", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 14},
			{Service: "repo1", Number: 15, Title: "I15", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 15},
			{Service: "repo1", Number: 16, Title: "I16", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 16},
			{Service: "repo1", Number: 17, Title: "I17", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 17},
		},
	}
	if err := s.saveIssues(context.Background(), cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	delay := s.hardSync()
	if delay != time.Hour {
		t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
	}
	if len(getter.urls) != 9 {
		t.Fatalf("expected 9 GET calls (1 GetIssues + 8 GetIssueLocal), got %d: %v", len(getter.urls), getter.urls)
	}

	got := readRawConfig(t, s)
	wantStates := map[int32]pb.Issue_IssueState{
		10: pb.Issue_CLOSED,
		11: pb.Issue_CLOSED,
		12: pb.Issue_OPEN,
		13: pb.Issue_OPEN,
		14: pb.Issue_OPEN,
		15: pb.Issue_OPEN,
		16: pb.Issue_OPEN,
		17: pb.Issue_CLOSED,
	}
	for _, is := range got.GetIssues() {
		want, ok := wantStates[is.GetNumber()]
		if !ok {
			t.Fatalf("unexpected issue %+v", is)
		}
		if is.GetState() != want {
			t.Errorf("issue #%d state = %v, want %v", is.GetNumber(), is.GetState(), want)
		}
	}
}

func TestHardSyncZeroAndNegativeIssueNumberNoAPICall(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"

	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1URL: {
				body: makeOpenIssuesJSON([]*pb.Issue{{Service: "repo1", Number: 1, Title: "Valid"}}, "2026-12-10T11:00:00Z"),
			},
		},
	}
	s := newHardSyncTestBridge(t, fixedNow, getter)

	rawCfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues: []*pb.Issue{
			{Service: "repo1", Number: 0, Title: "Zero", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 100},
			{Service: "repo1", Number: -1, Title: "Negative", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 101},
			{Service: "repo1", Number: 1, Title: "Valid", State: pb.Issue_OPEN, DateAdded: fixedNow.Unix(), Uid: 102},
		},
	}
	if err := s.GoServer.KSclient.Save(context.Background(), CONFIG, rawCfg); err != nil {
		t.Fatalf("KSclient.Save failed: %v", err)
	}

	delay := s.hardSync()
	if delay != time.Hour {
		t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
	}
	if len(getter.urls) != 1 || getter.urls[0] != page1URL {
		t.Errorf("expected only 1 GET call to %s, got %v", page1URL, getter.urls)
	}
}

func TestHardSyncReadAndSaveFailuresDoNotCrash(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const page1URL = "https://api.github.com/issues?state=open&filter=all&per_page=100"

	t.Run("readIssues failure returns 1h without crashing or calling GitHub", func(t *testing.T) {
		getter := &paginatedTestGetter{}
		s := newHardSyncTestBridge(t, fixedNow, getter)

		delay := s.hardSync()
		if delay != time.Hour {
			t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
		}
		if len(getter.urls) != 0 {
			t.Errorf("expected 0 GET calls on readIssues failure, got %v", getter.urls)
		}
	})

	t.Run("saveIssues failure (empty ExternalIP) returns 1h without crashing", func(t *testing.T) {
		getter := &paginatedTestGetter{
			responses: map[string]stubPageResponse{
				page1URL: {
					body: makeOpenIssuesJSON([]*pb.Issue{{Service: "repo1", Number: 5, Title: "New"}}, "2026-12-10T11:00:00Z"),
				},
			},
		}
		s := newHardSyncTestBridge(t, fixedNow, getter)

		rawCfg := &pb.Config{
			ExternalIP:     "",
			JobsOfInterest: []string{"repo1"},
		}
		if err := s.GoServer.KSclient.Save(context.Background(), CONFIG, rawCfg); err != nil {
			t.Fatalf("KSclient.Save failed: %v", err)
		}

		delay := s.hardSync()
		if delay != time.Hour {
			t.Errorf("hardSync() delay = %v, want %v", delay, time.Hour)
		}
		if len(getter.urls) != 1 {
			t.Errorf("expected 1 GET call, got %v", getter.urls)
		}
	})
}
