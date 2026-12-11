package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	keystoreclient "github.com/brotherlogic/keystore/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/brotherlogic/githubcard/proto"
)

type patchCall struct {
	url  string
	data string
}

type mockPatchGetter struct {
	mu          sync.Mutex
	patchCalls  []patchCall
	statusCode  int
	headers     http.Header
	body        string
	patchErr    error
	startedCh   chan struct{}
	releaseCh   chan struct{}
	signalOnce  sync.Once
}

func (g *mockPatchGetter) Post(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected POST to %s", url)
}

func (g *mockPatchGetter) Put(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PUT to %s", url)
}

func (g *mockPatchGetter) Delete(url string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected DELETE to %s", url)
}

func (g *mockPatchGetter) Get(ctx context.Context, url string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected GET to %s", url)
}

func (g *mockPatchGetter) Patch(url string, data string) (*http.Response, error) {
	g.mu.Lock()
	g.patchCalls = append(g.patchCalls, patchCall{url: url, data: data})
	startedCh := g.startedCh
	releaseCh := g.releaseCh
	code := g.statusCode
	if code == 0 {
		code = http.StatusOK
	}
	hdr := make(http.Header)
	for k, vals := range g.headers {
		hdr[k] = append([]string(nil), vals...)
	}
	body := g.body
	patchErr := g.patchErr
	g.mu.Unlock()

	if startedCh != nil {
		g.signalOnce.Do(func() {
			close(startedCh)
		})
	}
	if releaseCh != nil {
		<-releaseCh
	}

	if patchErr != nil {
		return nil, patchErr
	}

	return &http.Response{
		StatusCode: code,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func (g *mockPatchGetter) calls() []patchCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]patchCall, len(g.patchCalls))
	copy(out, g.patchCalls)
	return out
}

func (g *mockPatchGetter) setResponse(statusCode int, headers http.Header, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.statusCode = statusCode
	g.headers = headers
	g.body = body
}

func newDeleteTestBridge(t *testing.T, issues []*pb.Issue, titleToIssue map[string]string) (*GithubBridge, *mockPatchGetter, *[]*pb.Issue, *time.Time) {
	t.Helper()
	s := InitTest()
	s.GoServer.KSclient = *keystoreclient.GetTestClient(t.TempDir())

	getter := &mockPatchGetter{statusCode: http.StatusOK, body: `{}`}
	s.getter = getter

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var notifyMu sync.Mutex
	var notified []*pb.Issue
	s.notifyFn = func(ctx context.Context, issue *pb.Issue) {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		notified = append(notified, issue)
	}

	if titleToIssue == nil {
		titleToIssue = make(map[string]string)
	}

	cfg := &pb.Config{
		ExternalIP:     "1.2.3.4",
		JobsOfInterest: []string{"repo1"},
		Issues:         issues,
		TitleToIssue:   titleToIssue,
	}
	if err := s.saveIssues(context.Background(), cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}

	return s, getter, &notified, &now
}

func TestDeleteIssueSkipsInvalidAndZeroNumber(t *testing.T) {
	s, getter, _, _ := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 10, Title: "Open", State: pb.Issue_OPEN},
	}, nil)

	ctx := context.Background()
	cases := []*pb.DeleteRequest{
		nil,
		{},
		{Issue: &pb.Issue{Service: "repo1", Number: 0}},
		{Issue: &pb.Issue{Service: "repo1", Number: -1}},
		{Issue: &pb.Issue{Service: "", Number: 10}},
	}

	for i, req := range cases {
		if _, err := s.DeleteIssue(ctx, req); err != nil {
			t.Errorf("case %d: expected nil error, got %v", i, err)
		}
	}

	if calls := getter.calls(); len(calls) != 0 {
		t.Errorf("expected 0 PATCH calls for invalid inputs, got %d: %+v", len(calls), calls)
	}
}

func TestDeleteIssueSkipsAbsentFromConfig(t *testing.T) {
	s, getter, _, _ := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 10, Title: "Open", State: pb.Issue_OPEN},
	}, nil)

	if _, err := s.DeleteIssue(context.Background(), &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 99},
	}); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if calls := getter.calls(); len(calls) != 0 {
		t.Errorf("expected 0 PATCH calls when issue is absent from config, got %d", len(calls))
	}
}

func TestDeleteIssueSkipsAlreadyClosedInConfig(t *testing.T) {
	s, getter, _, _ := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 10, Title: "Closed", State: pb.Issue_CLOSED, DateAdded: time.Now().Unix()},
	}, map[string]string{"Closed": "repo1/10"})

	ctx := context.Background()
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if calls := getter.calls(); len(calls) != 0 {
		t.Errorf("expected 0 PATCH calls for already closed issue in config, got %d", len(calls))
	}

	cfg, err := s.readIssues(ctx)
	if err != nil {
		t.Fatalf("readIssues failed: %v", err)
	}
	if len(cfg.GetIssues()) != 0 {
		t.Errorf("expected closed issue to be removed from config.Issues, got %v", cfg.GetIssues())
	}
	if len(cfg.GetTitleToIssue()) != 0 {
		t.Errorf("expected TitleToIssue entry to be removed, got %v", cfg.GetTitleToIssue())
	}
}

func TestDeleteIssueSkipsWebhookFromReceiver(t *testing.T) {
	t.Run("from receiver", func(t *testing.T) {
		s, getter, notified, _ := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 10, Title: "t", State: pb.Issue_OPEN},
		}, map[string]string{"t": "repo1/10"})

		ctx := context.Background()
		if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
			Issue: &pb.Issue{Service: "repo1", Number: 10, Origin: pb.Issue_FROM_RECEIVER},
		}); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}

		if calls := getter.calls(); len(calls) != 0 {
			t.Errorf("expected 0 PATCH calls for webhook FROM_RECEIVER, got %d", len(calls))
		}
		if len(*notified) != 1 {
			t.Errorf("expected 1 subscriber notification, got %d", len(*notified))
		}

		cfg, err := s.readIssues(ctx)
		if err != nil {
			t.Fatalf("readIssues failed: %v", err)
		}
		if len(cfg.GetIssues()) != 0 {
			t.Errorf("expected issue to be removed from config.Issues, got %v", cfg.GetIssues())
		}
		if len(cfg.GetTitleToIssue()) != 0 {
			t.Errorf("expected TitleToIssue entry to be removed, got %v", cfg.GetTitleToIssue())
		}
	})

	t.Run("request state closed", func(t *testing.T) {
		s, getter, notified, _ := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 11, Title: "t2", State: pb.Issue_OPEN},
		}, map[string]string{"t2": "repo1/11"})

		ctx := context.Background()
		if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
			Issue: &pb.Issue{Service: "repo1", Number: 11, State: pb.Issue_CLOSED},
		}); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}

		if calls := getter.calls(); len(calls) != 0 {
			t.Errorf("expected 0 PATCH calls for request with State=CLOSED, got %d", len(calls))
		}
		if len(*notified) != 1 {
			t.Errorf("expected 1 subscriber notification, got %d", len(*notified))
		}

		cfg, err := s.readIssues(ctx)
		if err != nil {
			t.Fatalf("readIssues failed: %v", err)
		}
		if len(cfg.GetIssues()) != 0 {
			t.Errorf("expected issue to be removed from config.Issues, got %v", cfg.GetIssues())
		}
	})
}

func TestDeleteIssueClosesOpenIssueAndDeduplicates(t *testing.T) {
	s, getter, notified, now := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 10, Title: "t", State: pb.Issue_OPEN},
	}, map[string]string{"t": "repo1/10"})

	ctx := context.Background()
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("first DeleteIssue failed: %v", err)
	}

	calls := getter.calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 PATCH call, got %d", len(calls))
	}
	wantURL := "https://api.github.com/repos/brotherlogic/repo1/issues/10"
	if calls[0].url != wantURL {
		t.Errorf("expected PATCH URL %q, got %q", wantURL, calls[0].url)
	}
	if len(*notified) != 1 {
		t.Errorf("expected 1 subscriber notification, got %d", len(*notified))
	}

	cfg, err := s.readIssues(ctx)
	if err != nil {
		t.Fatalf("readIssues failed: %v", err)
	}
	if len(cfg.GetIssues()) != 0 || len(cfg.GetTitleToIssue()) != 0 {
		t.Errorf("expected issue and TitleToIssue removed, got issues=%v map=%v", cfg.GetIssues(), cfg.GetTitleToIssue())
	}

	// Immediate second call should be deduplicated
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("second DeleteIssue failed: %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Errorf("expected 0 additional PATCH calls on immediate repeat, got %d total", len(getter.calls()))
	}

	// Re-save open issue externally while still inside recentCloseTTL -> still deduplicated
	cfg.Issues = []*pb.Issue{{Service: "repo1", Number: 10, Title: "t", State: pb.Issue_OPEN}}
	if err := s.saveIssues(ctx, cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("third DeleteIssue within TTL failed: %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Errorf("expected 0 additional PATCH calls within recentCloseTTL, got %d total", len(getter.calls()))
	}

	// Advance clock past recentCloseTTL -> no longer deduplicated
	*now = now.Add(recentCloseTTL + time.Second)
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("DeleteIssue after TTL failed: %v", err)
	}
	if len(getter.calls()) != 2 {
		t.Errorf("expected PATCH after TTL expiration, got %d total", len(getter.calls()))
	}

	// Re-save and clearRecentlyClosed -> no longer deduplicated
	cfg.Issues = []*pb.Issue{{Service: "repo1", Number: 10, Title: "t", State: pb.Issue_OPEN}}
	if err := s.saveIssues(ctx, cfg); err != nil {
		t.Fatalf("saveIssues failed: %v", err)
	}
	s.clearRecentlyClosed(issueKey("repo1", 10))
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 10},
	}); err != nil {
		t.Fatalf("DeleteIssue after clearRecentlyClosed failed: %v", err)
	}
	if len(getter.calls()) != 3 {
		t.Errorf("expected PATCH after clearRecentlyClosed, got %d total", len(getter.calls()))
	}
}

func TestDeleteIssueDeduplicatesConcurrentCalls(t *testing.T) {
	s, getter, _, _ := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 10, Title: "t", State: pb.Issue_OPEN},
	}, nil)

	getter.startedCh = make(chan struct{})
	getter.releaseCh = make(chan struct{})

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.DeleteIssue(context.Background(), &pb.DeleteRequest{
			Issue: &pb.Issue{Service: "repo1", Number: 10},
		})
		errs <- err
	}()

	<-getter.startedCh

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.DeleteIssue(context.Background(), &pb.DeleteRequest{
			Issue: &pb.Issue{Service: "repo1", Number: 10},
		})
		errs <- err
	}()

	// Give the second goroutine a brief moment to hit tryStartClosing while first is in-flight
	time.Sleep(20 * time.Millisecond)
	close(getter.releaseCh)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("unexpected error from concurrent DeleteIssue: %v", err)
		}
	}

	if calls := getter.calls(); len(calls) != 1 {
		t.Errorf("expected exactly 1 PATCH call for concurrent closes, got %d", len(calls))
	}
}

func TestDeleteIssueNotFoundReturnsCodesNotFoundAndCleansConfig(t *testing.T) {
	s, getter, _, _ := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 404, Title: "missing", State: pb.Issue_OPEN},
	}, map[string]string{"missing": "repo1/404"})
	getter.setResponse(http.StatusNotFound, nil, `{"message":"Not Found"}`)

	ctx := context.Background()
	_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 404},
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected codes.NotFound, got %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Fatalf("expected 1 PATCH call, got %d", len(getter.calls()))
	}

	cfg, readErr := s.readIssues(ctx)
	if readErr != nil {
		t.Fatalf("readIssues failed: %v", readErr)
	}
	if len(cfg.GetIssues()) != 0 || len(cfg.GetTitleToIssue()) != 0 {
		t.Errorf("expected 404 issue cleaned from config, got issues=%v map=%v", cfg.GetIssues(), cfg.GetTitleToIssue())
	}

	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 404},
	}); err != nil {
		t.Fatalf("expected second call to return nil, got %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Errorf("expected 0 additional PATCH calls, got %d", len(getter.calls()))
	}
}

func TestDeleteIssueRateLimit403RetryAfterBacksOff(t *testing.T) {
	s, getter, _, now := newDeleteTestBridge(t, []*pb.Issue{
		{Service: "repo1", Number: 50, Title: "rl", State: pb.Issue_OPEN},
	}, nil)
	getter.setResponse(http.StatusForbidden, http.Header{"Retry-After": []string{"60"}}, `{"message":"API rate limit exceeded"}`)

	ctx := context.Background()
	_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 50},
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected codes.ResourceExhausted, got %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Fatalf("expected 1 PATCH call, got %d", len(getter.calls()))
	}

	// Issue must remain in config.Issues so it can be retried after backoff
	cfg, readErr := s.readIssues(ctx)
	if readErr != nil {
		t.Fatalf("readIssues failed: %v", readErr)
	}
	if len(cfg.GetIssues()) != 1 {
		t.Fatalf("expected issue to remain in config after 403, got %d issues", len(cfg.GetIssues()))
	}

	// 30s later: still backed off, 0 additional PATCH calls
	*now = now.Add(30 * time.Second)
	_, err = s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 50},
	})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected codes.ResourceExhausted during backoff, got %v", err)
	}
	if len(getter.calls()) != 1 {
		t.Fatalf("expected 0 additional PATCH calls during backoff, got %d total", len(getter.calls()))
	}

	// Advance +31s (total +61s): backoff expired, switch to 200 OK
	*now = now.Add(31 * time.Second)
	getter.setResponse(http.StatusOK, nil, `{}`)
	if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{
		Issue: &pb.Issue{Service: "repo1", Number: 50},
	}); err != nil {
		t.Fatalf("expected retry after backoff to succeed, got %v", err)
	}
	if len(getter.calls()) != 2 {
		t.Fatalf("expected 2 PATCH calls total, got %d", len(getter.calls()))
	}

	cfg, readErr = s.readIssues(ctx)
	if readErr != nil {
		t.Fatalf("readIssues failed: %v", readErr)
	}
	if len(cfg.GetIssues()) != 0 {
		t.Errorf("expected issue removed from config after successful retry, got %v", cfg.GetIssues())
	}
}

func TestDeleteIssueRateLimitXRateLimitResetAndDefaultBackoff(t *testing.T) {
	t.Run("X-RateLimit-Reset on 403", func(t *testing.T) {
		s, getter, _, now := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 1, State: pb.Issue_OPEN},
		}, nil)
		resetUnix := now.Add(120 * time.Second).Unix()
		getter.setResponse(http.StatusForbidden, http.Header{
			"X-Ratelimit-Remaining": []string{"0"},
			"X-Ratelimit-Reset":     []string{strconv.FormatInt(resetUnix, 10)},
		}, `rate limited`)

		ctx := context.Background()
		_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 1}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted, got %v", err)
		}

		*now = now.Add(119 * time.Second)
		_, err = s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 1}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted before reset, got %v", err)
		}
		if len(getter.calls()) != 1 {
			t.Errorf("expected PATCH suppressed until reset, got %d calls", len(getter.calls()))
		}

		*now = now.Add(2 * time.Second)
		getter.setResponse(http.StatusOK, nil, `{}`)
		if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 1}}); err != nil {
			t.Fatalf("expected success after reset, got %v", err)
		}
		if len(getter.calls()) != 2 {
			t.Errorf("expected 2 PATCH calls, got %d", len(getter.calls()))
		}
	})

	t.Run("403 without headers uses defaultRateLimitBackoff", func(t *testing.T) {
		s, getter, _, now := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 2, State: pb.Issue_OPEN},
		}, nil)
		getter.setResponse(http.StatusForbidden, nil, `forbidden`)

		ctx := context.Background()
		_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 2}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted, got %v", err)
		}

		*now = now.Add(defaultRateLimitBackoff - time.Second)
		_, err = s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 2}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted during default backoff, got %v", err)
		}
		if len(getter.calls()) != 1 {
			t.Errorf("expected 1 PATCH call during default backoff, got %d", len(getter.calls()))
		}

		*now = now.Add(2 * time.Second)
		getter.setResponse(http.StatusOK, nil, `{}`)
		if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 2}}); err != nil {
			t.Fatalf("expected success after default backoff, got %v", err)
		}
		if len(getter.calls()) != 2 {
			t.Errorf("expected 2 PATCH calls, got %d", len(getter.calls()))
		}
	})

	t.Run("429 with Retry-After", func(t *testing.T) {
		s, getter, _, now := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 3, State: pb.Issue_OPEN},
		}, nil)
		getter.setResponse(http.StatusTooManyRequests, http.Header{
			"Retry-After": []string{"45"},
		}, `too many requests`)

		ctx := context.Background()
		_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 3}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted, got %v", err)
		}

		*now = now.Add(30 * time.Second)
		_, err = s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 3}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected ResourceExhausted during 429 backoff, got %v", err)
		}
		if len(getter.calls()) != 1 {
			t.Errorf("expected 1 PATCH call during 429 backoff, got %d", len(getter.calls()))
		}
	})

	t.Run("200 with X-RateLimit-Remaining 0 proactively backs off", func(t *testing.T) {
		s, getter, _, now := newDeleteTestBridge(t, []*pb.Issue{
			{Service: "repo1", Number: 4, State: pb.Issue_OPEN},
			{Service: "repo1", Number: 5, State: pb.Issue_OPEN},
		}, nil)
		resetUnix := now.Add(90 * time.Second).Unix()
		getter.setResponse(http.StatusOK, http.Header{
			"X-Ratelimit-Remaining": []string{"0"},
			"X-Ratelimit-Reset":     []string{strconv.FormatInt(resetUnix, 10)},
		}, `{}`)

		ctx := context.Background()
		if _, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 4}}); err != nil {
			t.Fatalf("expected first 200 to succeed, got %v", err)
		}
		if len(getter.calls()) != 1 {
			t.Fatalf("expected 1 PATCH call, got %d", len(getter.calls()))
		}

		_, err := s.DeleteIssue(ctx, &pb.DeleteRequest{Issue: &pb.Issue{Service: "repo1", Number: 5}})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("expected proactive ResourceExhausted for second issue, got %v", err)
		}
		if len(getter.calls()) != 1 {
			t.Errorf("expected 0 additional PATCH calls while proactively backed off, got %d total", len(getter.calls()))
		}
	})
}

func TestProdHTTPGetterPatchIntegration(t *testing.T) {
	var mode string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("expected PATCH, got %s", r.Method)
		}
		switch mode {
		case "403":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"rate limit"}`))
		case "404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"closed"}`))
		}
	}))
	defer server.Close()

	s := Init()
	s.getter = prodHTTPGetter{accessToken: "tok"}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.nowFn = func() time.Time { return now }

	mode = "403"
	_, err := s.patchURL(server.URL, `{"state":"closed"}`)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted on 403, got %v", err)
	}

	// Verify backoff is active for 30s
	if _, limited := s.isRateLimited(); !limited {
		t.Fatalf("expected rate limit backoff to be active after 403 with Retry-After")
	}
	_, err = s.patchURL(server.URL, `{"state":"closed"}`)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("expected ResourceExhausted during active backoff, got %v", err)
	}

	now = now.Add(31 * time.Second)
	mode = "404"
	_, err = s.patchURL(server.URL, `{"state":"closed"}`)
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound on 404, got %v", err)
	}

	mode = "200"
	resp, err := s.patchURL(server.URL, `{"state":"closed"}`)
	if err != nil {
		t.Fatalf("expected nil error on 200, got %v", err)
	}
	if resp == nil {
		t.Fatalf("expected non-nil response on 200")
	}
	_ = resp.Body.Close()
}
