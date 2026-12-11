package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	pbgh "github.com/brotherlogic/githubcard/proto"
)

type stubPageResponse struct {
	statusCode int
	headers    http.Header
	body       string
	err        error
}

type paginatedTestGetter struct {
	urls      []string
	responses map[string]stubPageResponse
	handler   func(ctx context.Context, url string) (*http.Response, error)
}

func (g *paginatedTestGetter) Post(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected POST to %s", url)
}

func (g *paginatedTestGetter) Patch(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PATCH to %s", url)
}

func (g *paginatedTestGetter) Put(url string, data string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected PUT to %s", url)
}

func (g *paginatedTestGetter) Delete(url string) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected DELETE to %s", url)
}

func (g *paginatedTestGetter) Get(ctx context.Context, url string) (*http.Response, error) {
	g.urls = append(g.urls, url)
	if g.handler != nil {
		return g.handler(ctx, url)
	}
	resp, ok := g.responses[url]
	if !ok {
		return nil, fmt.Errorf("unexpected GET to %s", url)
	}
	if resp.err != nil {
		return nil, resp.err
	}
	status := resp.statusCode
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Header:     resp.headers,
		Body:       io.NopCloser(strings.NewReader(resp.body)),
	}, nil
}

func TestReadIssues(t *testing.T) {
	s := InitTest()

	issues, err := s.GetIssues(context.Background())
	if err != nil {
		t.Errorf("What: %v", err)
	}

	if len(issues) == 0 {
		t.Fatalf("No issues returned")
	}

	if issues[0].Title == "" || issues[0].Number == 0 {
		t.Errorf("Bad read on issue: %v", issues[0])
	}

	if issues[0].DateAdded == 0 {
		t.Errorf("We haven't read the date: %v", issues[0])
	}

	if len(issues) != 1 {
		t.Errorf("Pull request counted as issue: %v", len(issues))
	}
}

func TestGetIssuesSinglePage(t *testing.T) {
	const expectedURL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	s := InitTest()
	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			expectedURL: {
				body: `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/42","title":"Single issue","body":"body text","created_at":"2026-01-02T03:04:05Z"}]`,
			},
		},
	}
	s.getter = getter

	issues, err := s.GetIssues(context.Background())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if len(getter.urls) != 1 || getter.urls[0] != expectedURL {
		t.Fatalf("expected 1 GET to %s, got %v", expectedURL, getter.urls)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	wantDate, _ := time.Parse(time.RFC3339, "2026-01-02T03:04:05Z")
	got := issues[0]
	if got.GetService() != "repo1" || got.GetNumber() != 42 || got.GetTitle() != "Single issue" || got.GetBody() != "body text" || got.GetDateAdded() != wantDate.Unix() {
		t.Errorf("unexpected parsed issue: %+v", got)
	}
}

func TestGetIssuesMultiPageAndExcludesPRs(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	const page2 = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"
	const page3 = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=3"

	s := InitTest()
	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1: {
				headers: http.Header{
					"Link": []string{fmt.Sprintf(`<%s>; rel="next", <%s>; rel="last"`, page2, page3)},
				},
				body: `[
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/1","title":"Issue 1","body":"b1","created_at":"2026-01-01T00:00:00Z"},
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/2","title":"PR 2","body":"pr","created_at":"2026-01-01T00:00:00Z","pull_request":{"url":"https://api.github.com/repos/brotherlogic/repo1/pulls/2"}}
				]`,
			},
			page2: {
				headers: http.Header{
					"Link": []string{fmt.Sprintf(`<%s>; rel=next, <%s>; rel="prev"`, page3, page1)},
				},
				body: `[
					{"url":"https://api.github.com/repos/brotherlogic/repo2/issues/3","title":"Issue 3","body":"b3","created_at":"2026-01-01T00:00:00Z"}
				]`,
			},
			page3: {
				headers: http.Header{
					"Link": []string{fmt.Sprintf(`<%s>; rel="prev"`, page2)},
				},
				body: `[
					{"url":"https://api.github.com/repos/brotherlogic/repo3/issues/4","title":"Issue 4","body":"b4","created_at":"2026-01-01T00:00:00Z"}
				]`,
			},
		},
	}
	s.getter = getter

	issues, err := s.GetIssues(context.Background())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if len(getter.urls) != 3 {
		t.Fatalf("expected 3 GET calls, got %d (%v)", len(getter.urls), getter.urls)
	}
	if len(issues) != 3 {
		t.Fatalf("expected 3 non-PR issues, got %d (%+v)", len(issues), issues)
	}
	want := []*pbgh.Issue{
		{Service: "repo1", Number: 1, Title: "Issue 1"},
		{Service: "repo2", Number: 3, Title: "Issue 3"},
		{Service: "repo3", Number: 4, Title: "Issue 4"},
	}
	for i, w := range want {
		if issues[i].GetService() != w.Service || issues[i].GetNumber() != w.Number || issues[i].GetTitle() != w.Title {
			t.Errorf("issue[%d] = %+v, want service=%s number=%d title=%s", i, issues[i], w.Service, w.Number, w.Title)
		}
	}
}

func TestGetIssuesZeroOpenIssues(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	s := InitTest()
	s.getter = &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1: {body: `[]`},
		},
	}

	issues, err := s.GetIssues(context.Background())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues, got %d", len(issues))
	}
}

func TestGetIssuesCrossPageDeduplication(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	const page2 = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"

	s := InitTest()
	s.getter = &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1: {
				headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2)}},
				body: `[
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/10","title":"Issue 10","body":"b","created_at":"2026-01-01T00:00:00Z"},
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/11","title":"Issue 11","body":"b","created_at":"2026-01-01T00:00:00Z"}
				]`,
			},
			page2: {
				body: `[
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/10","title":"Issue 10","body":"b","created_at":"2026-01-01T00:00:00Z"},
					{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/12","title":"Issue 12","body":"b","created_at":"2026-01-01T00:00:00Z"}
				]`,
			},
		},
	}

	issues, err := s.GetIssues(context.Background())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if len(issues) != 3 {
		t.Fatalf("expected 3 deduplicated issues, got %d (%+v)", len(issues), issues)
	}
	if issues[0].GetNumber() != 10 || issues[1].GetNumber() != 11 || issues[2].GetNumber() != 12 {
		t.Errorf("unexpected issue numbers: %+v", issues)
	}
}

func TestGetIssuesMidPaginationErrors(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	const page2 = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"

	t.Run("429 rate limit on page 2 aborts atomically", func(t *testing.T) {
		s := InitTest()
		s.nowFn = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
		s.getter = &paginatedTestGetter{
			responses: map[string]stubPageResponse{
				page1: {
					headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2)}},
					body:    `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/1","title":"Issue 1","body":"b","created_at":"2026-01-01T00:00:00Z"}]`,
				},
				page2: {
					statusCode: http.StatusTooManyRequests,
					headers:    http.Header{"Retry-After": []string{"120"}},
					body:       `rate limited`,
				},
			},
		}

		issues, err := s.GetIssues(context.Background())
		if err == nil {
			t.Fatalf("expected error, got nil (issues=%+v)", issues)
		}
		if issues != nil {
			t.Errorf("expected nil issues on atomic abort, got %+v", issues)
		}
		var rlErr *rateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *rateLimitError, got %T (%v)", err, err)
		}
		if rlErr.StatusCode != http.StatusTooManyRequests || !rlErr.HasReset {
			t.Errorf("unexpected rateLimitError fields: %+v", rlErr)
		}
	})

	t.Run("403 rate limit on page 2 aborts atomically", func(t *testing.T) {
		s := InitTest()
		s.getter = &paginatedTestGetter{
			responses: map[string]stubPageResponse{
				page1: {
					headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2)}},
					body:    `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/1","title":"Issue 1","body":"b","created_at":"2026-01-01T00:00:00Z"}]`,
				},
				page2: {
					statusCode: http.StatusForbidden,
					headers: http.Header{
						"X-RateLimit-Remaining": []string{"0"},
						"X-RateLimit-Reset":     []string{"1767269100"},
					},
					body: `API rate limit exceeded`,
				},
			},
		}

		issues, err := s.GetIssues(context.Background())
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if issues != nil {
			t.Errorf("expected nil issues on atomic abort, got %+v", issues)
		}
		var rlErr *rateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("expected *rateLimitError, got %T (%v)", err, err)
		}
	})

	t.Run("500 on page 2 aborts atomically", func(t *testing.T) {
		s := InitTest()
		s.getter = &paginatedTestGetter{
			responses: map[string]stubPageResponse{
				page1: {
					headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2)}},
					body:    `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/1","title":"Issue 1","body":"b","created_at":"2026-01-01T00:00:00Z"}]`,
				},
				page2: {
					statusCode: http.StatusInternalServerError,
					body:       `internal server error`,
				},
			},
		}

		issues, err := s.GetIssues(context.Background())
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if issues != nil {
			t.Errorf("expected nil issues on atomic abort, got %+v", issues)
		}
		if !strings.Contains(err.Error(), "500") {
			t.Errorf("expected 500 error, got %v", err)
		}
	})
}

func TestGetIssuesMalformedJSON(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	s := InitTest()
	s.getter = &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1: {body: `{not-json`},
		},
	}

	issues, err := s.GetIssues(context.Background())
	if err == nil {
		t.Fatalf("expected error for malformed JSON, got nil")
	}
	if issues != nil {
		t.Errorf("expected nil issues, got %+v", issues)
	}
	if strings.Contains(err.Error(), "unexpected GET") {
		t.Errorf("expected JSON unmarshal error, got %v", err)
	}
}

func TestGetIssuesMalformedLinkHeaders(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	cases := []struct {
		name string
		link string
	}{
		{name: "missing angle brackets", link: `https://api.github.com/issues?page=2; rel="next"`},
		{name: "missing closing bracket", link: `<https://api.github.com/issues?page=2; rel="next"`},
		{name: "empty angle brackets", link: `<>; rel="next"`},
		{name: "invalid URL in brackets", link: `<https://api.github.com/%zz>; rel="next"`},
		{name: "garbage after closing bracket", link: `<https://api.github.com/issues?page=2> rel="next"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			s.getter = &paginatedTestGetter{
				responses: map[string]stubPageResponse{
					page1: {
						headers: http.Header{"Link": []string{tc.link}},
						body:    `[]`,
					},
				},
			}
			issues, err := s.GetIssues(context.Background())
			if err == nil {
				t.Fatalf("expected error for malformed Link %q, got nil", tc.link)
			}
			if issues != nil {
				t.Errorf("expected nil issues, got %+v", issues)
			}
			if !strings.Contains(err.Error(), "Link") {
				t.Errorf("expected Link parse error, got %v", err)
			}
		})
	}
}

func TestGetIssuesOffOriginLinkHeaders(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	cases := []struct {
		name string
		link string
	}{
		{name: "http scheme", link: `<http://api.github.com/issues?page=2>; rel="next"`},
		{name: "evil host", link: `<https://evil.example/issues?page=2>; rel="next"`},
		{name: "subdomain suffix trick", link: `<https://api.github.com.evil.example/issues?page=2>; rel="next"`},
		{name: "embedded userinfo", link: `<https://user:pass@api.github.com/issues?page=2>; rel="next"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			getter := &paginatedTestGetter{
				responses: map[string]stubPageResponse{
					page1: {
						headers: http.Header{"Link": []string{tc.link}},
						body:    `[]`,
					},
				},
			}
			s.getter = getter
			issues, err := s.GetIssues(context.Background())
			if err == nil {
				t.Fatalf("expected error for off-origin Link %q, got nil", tc.link)
			}
			if issues != nil {
				t.Errorf("expected nil issues, got %+v", issues)
			}
			if !strings.Contains(err.Error(), "disallowed Link next URL origin") {
				t.Errorf("expected disallowed origin error, got %v", err)
			}
			if len(getter.urls) != 1 {
				t.Errorf("expected off-origin Link never to be fetched, got URLs %v", getter.urls)
			}
		})
	}
}

func TestGetIssuesCyclicLink(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	const page2 = "https://api.github.com/issues?state=open&filter=all&per_page=100&page=2"

	s := InitTest()
	getter := &paginatedTestGetter{
		responses: map[string]stubPageResponse{
			page1: {
				headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page2)}},
				body:    `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/1","title":"Issue 1","body":"b","created_at":"2026-01-01T00:00:00Z"}]`,
			},
			page2: {
				headers: http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, page1)}},
				body:    `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/2","title":"Issue 2","body":"b","created_at":"2026-01-01T00:00:00Z"}]`,
			},
		},
	}
	s.getter = getter

	issues, err := s.GetIssues(context.Background())
	if err == nil {
		t.Fatalf("expected error for cyclic Link header, got nil")
	}
	if issues != nil {
		t.Errorf("expected nil issues, got %+v", issues)
	}
	if !strings.Contains(err.Error(), "cyclic pagination link") {
		t.Errorf("expected cyclic pagination link error, got %v", err)
	}
	if len(getter.urls) != 2 {
		t.Errorf("expected exactly 2 GET calls before cycle abort, got %d", len(getter.urls))
	}
}

func TestGetIssuesMaxPaginationDepth(t *testing.T) {
	s := InitTest()
	pageNum := 0
	getter := &paginatedTestGetter{
		handler: func(ctx context.Context, reqURL string) (*http.Response, error) {
			pageNum++
			nextURL := fmt.Sprintf("https://api.github.com/issues?state=open&filter=all&per_page=100&page=%d", pageNum+1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Link": []string{fmt.Sprintf(`<%s>; rel="next"`, nextURL)}},
				Body:       io.NopCloser(strings.NewReader(`[]`)),
			}, nil
		},
	}
	s.getter = getter

	issues, err := s.GetIssues(context.Background())
	if err == nil {
		t.Fatalf("expected max pagination depth error, got nil")
	}
	if issues != nil {
		t.Errorf("expected nil issues, got %+v", issues)
	}
	if !strings.Contains(err.Error(), "exceeded max pagination depth") {
		t.Errorf("expected max pagination depth error, got %v", err)
	}
	if len(getter.urls) != 50 {
		t.Errorf("expected abort at 50 pages, got %d GET calls", len(getter.urls))
	}
}

func TestGetIssuesMalformedIssueURL(t *testing.T) {
	const page1 = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	cases := []struct {
		name     string
		issueURL string
	}{
		{name: "too few segments", issueURL: "https://api.github.com/repos/brotherlogic/repo1"},
		{name: "wrong root segment", issueURL: "https://api.github.com/orgs/brotherlogic/repo1/issues/1"},
		{name: "wrong resource segment", issueURL: "https://api.github.com/repos/brotherlogic/repo1/pulls/1"},
		{name: "non-numeric issue number", issueURL: "https://api.github.com/repos/brotherlogic/repo1/issues/abc"},
		{name: "zero issue number", issueURL: "https://api.github.com/repos/brotherlogic/repo1/issues/0"},
		{name: "negative issue number", issueURL: "https://api.github.com/repos/brotherlogic/repo1/issues/-5"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := InitTest()
			s.getter = &paginatedTestGetter{
				responses: map[string]stubPageResponse{
					page1: {
						body: fmt.Sprintf(`[{"url":%q,"title":"Bad","body":"b","created_at":"2026-01-01T00:00:00Z"}]`, tc.issueURL),
					},
				},
			}
			issues, err := s.GetIssues(context.Background())
			if err == nil {
				t.Fatalf("expected error for malformed issue URL %q, got nil", tc.issueURL)
			}
			if issues != nil {
				t.Errorf("expected nil issues, got %+v", issues)
			}
			if strings.Contains(err.Error(), "unexpected GET") {
				t.Errorf("expected issue URL parse error, got %v", err)
			}
		})
	}
}

func TestParseNextLink(t *testing.T) {
	cases := []struct {
		name    string
		headers http.Header
		want    string
		wantErr bool
	}{
		{name: "nil headers", headers: nil, want: ""},
		{name: "prev only", headers: http.Header{"Link": []string{`<https://api.github.com/issues?page=1>; rel="prev"`}}, want: ""},
		{
			name: "multiple Link headers with next in second",
			headers: http.Header{
				"Link": []string{
					`<https://api.github.com/issues?page=1>; rel="prev"`,
					`<https://api.github.com/issues?page=3>; rel=next`,
				},
			},
			want: "https://api.github.com/issues?page=3",
		},
		{
			name:    "case-insensitive host and quoted rel",
			headers: http.Header{"Link": []string{`<https://API.GITHUB.COM/issues?page=2>; REL="NEXT"`}},
			want:    "https://API.GITHUB.COM/issues?page=2",
		},
		{
			name:    "off-origin host fails",
			headers: http.Header{"Link": []string{`<https://evil.example/issues?page=2>; rel="next"`}},
			wantErr: true,
		},
		{
			name:    "malformed entry fails",
			headers: http.Header{"Link": []string{`not-a-link`}},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseNextLink(tc.headers)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (link=%q)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseIssueURL(t *testing.T) {
	service, num, err := parseIssueURL("https://api.github.com/repos/brotherlogic/githubcard/issues/2337")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if service != "githubcard" || num != 2337 {
		t.Errorf("got (%q, %d), want (githubcard, 2337)", service, num)
	}

	for _, bad := range []string{
		"://bad-url",
		"https://api.github.com/repos/brotherlogic/githubcard",
		"https://api.github.com/repos/brotherlogic/githubcard/pulls/1",
		"https://api.github.com/repos/brotherlogic/githubcard/issues/0",
		"https://api.github.com/repos/brotherlogic/githubcard/issues/notanumber",
	} {
		if _, _, err := parseIssueURL(bad); err == nil {
			t.Errorf("expected error for %q, got nil", bad)
		}
	}
}
