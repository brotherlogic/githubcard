package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pbgh "github.com/brotherlogic/githubcard/proto"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/net/context"
)

const (
	openIssuesURL = "https://api.github.com/issues?state=open&filter=all&per_page=100"
	maxIssuePages = 50
)

func (g *GithubBridge) metrics(config *pbgh.Config) {
	counts := make(map[string]int32)
	for _, issue := range config.GetIssues() {
		if issue.State != pbgh.Issue_CLOSED {
			counts[issue.GetService()]++
		}
	}

	for service, count := range counts {
		issues.With(prometheus.Labels{"service": service}).Set(float64(count))
	}
}

type issueReturn struct {
	Url         string
	Title       string
	Body        string
	CreatedAt   string      `json:"created_at"`
	PullRequest PullRequest `json:"pull_request"`
}

type PullRequest struct {
	Url string
}

func splitLinkHeaderEntries(header string) []string {
	var entries []string
	var cur strings.Builder
	inBrackets := false
	inQuotes := false

	for i := 0; i < len(header); i++ {
		ch := header[i]
		switch ch {
		case '<':
			if !inQuotes {
				inBrackets = true
			}
			cur.WriteByte(ch)
		case '>':
			if !inQuotes {
				inBrackets = false
			}
			cur.WriteByte(ch)
		case '"':
			inQuotes = !inQuotes
			cur.WriteByte(ch)
		case ',':
			if !inBrackets && !inQuotes {
				entries = append(entries, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	entries = append(entries, cur.String())
	return entries
}

func isNextRelParam(param string) bool {
	parts := strings.SplitN(strings.TrimSpace(param), "=", 2)
	if len(parts) != 2 {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(parts[0]), "rel") {
		return false
	}
	val := strings.TrimSpace(parts[1])
	val = strings.TrimPrefix(val, `"`)
	val = strings.TrimSuffix(val, `"`)
	for _, tok := range strings.Fields(val) {
		if strings.EqualFold(tok, "next") {
			return true
		}
	}
	return false
}

// parseNextLink extracts and validates the RFC 5988 Link rel="next" URL for api.github.com.
func parseNextLink(headers http.Header) (string, error) {
	for _, headerVal := range headers.Values("Link") {
		if strings.TrimSpace(headerVal) == "" {
			continue
		}
		for _, entry := range splitLinkHeaderEntries(headerVal) {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" {
				continue
			}
			if !strings.HasPrefix(trimmed, "<") {
				return "", fmt.Errorf("malformed Link header entry %q: missing leading '<'", trimmed)
			}
			endIdx := strings.IndexByte(trimmed, '>')
			if endIdx <= 1 {
				return "", fmt.Errorf("malformed Link header entry %q: missing or empty '<...>' URL", trimmed)
			}
			rawURL := trimmed[1:endIdx]
			rest := strings.TrimSpace(trimmed[endIdx+1:])
			if rest != "" && !strings.HasPrefix(rest, ";") {
				return "", fmt.Errorf("malformed Link header entry %q: expected ';' parameters after '>'", trimmed)
			}

			isNext := false
			for _, param := range strings.Split(rest, ";") {
				if isNextRelParam(param) {
					isNext = true
					break
				}
			}
			if !isNext {
				continue
			}

			u, err := url.Parse(rawURL)
			if err != nil {
				return "", fmt.Errorf("invalid Link next URL %q: %w", rawURL, err)
			}
			if u.Scheme != "https" || !strings.EqualFold(u.Host, "api.github.com") || u.Path == "" || u.User != nil {
				return "", fmt.Errorf("disallowed Link next URL origin %q", rawURL)
			}
			return rawURL, nil
		}
	}
	return "", nil
}

// parseIssueURL extracts repository service name and issue number from a GitHub issue API URL.
func parseIssueURL(rawURL string) (string, int32, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", 0, fmt.Errorf("invalid issue URL %q: %w", rawURL, err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 5 || parts[0] != "repos" || parts[1] == "" || parts[2] == "" || parts[3] != "issues" {
		return "", 0, fmt.Errorf("unexpected issue URL path %q", rawURL)
	}
	num, err := strconv.ParseInt(parts[4], 10, 32)
	if err != nil || num <= 0 {
		return "", 0, fmt.Errorf("invalid issue number in URL %q", rawURL)
	}
	return parts[2], int32(num), nil
}

// GetIssues Gets github issues for a given project
func (b *GithubBridge) GetIssues(ctx context.Context) ([]*pbgh.Issue, error) {
	nextURL := openIssuesURL
	visited := make(map[string]struct{})
	seen := make(map[string]struct{})
	pageCount := 0
	issues := make([]*pbgh.Issue, 0)

	for {
		if pageCount >= maxIssuePages {
			return nil, fmt.Errorf("exceeded max pagination depth (%d)", maxIssuePages)
		}
		if _, ok := visited[nextURL]; ok {
			return nil, fmt.Errorf("detected cyclic pagination link: %s", nextURL)
		}
		visited[nextURL] = struct{}{}
		pageCount++

		body, headers, err := b.visitURLWithHeaders(ctx, nextURL)
		if err != nil {
			return nil, err
		}

		var issuesRet []*issueReturn
		if err := json.Unmarshal([]byte(body), &issuesRet); err != nil {
			return nil, err
		}

		for _, ir := range issuesRet {
			if ir.PullRequest.Url != "" {
				continue
			}
			service, number, err := parseIssueURL(ir.Url)
			if err != nil {
				return nil, err
			}
			date, err := time.Parse(time.RFC3339, ir.CreatedAt)
			if err != nil {
				return nil, err
			}
			key := issueKey(service, number)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			issues = append(issues, &pbgh.Issue{
				Service:   service,
				Number:    number,
				Title:     ir.Title,
				Body:      ir.Body,
				DateAdded: date.Unix(),
			})
		}

		next, err := parseNextLink(headers)
		if err != nil {
			return nil, err
		}
		if next == "" {
			break
		}
		nextURL = next
	}

	return issues, nil
}
