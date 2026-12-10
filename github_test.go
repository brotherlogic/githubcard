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
