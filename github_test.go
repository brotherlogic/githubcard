package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	keystoreclient "github.com/brotherlogic/keystore/client"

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
			"https://api.github.com/issues?state=open&filter=all": `[{"url":"https://api.github.com/repos/brotherlogic/repo1/issues/10","title":"Open issue","body":"body","created_at":"2026-01-01T00:00:00Z"}]`,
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
