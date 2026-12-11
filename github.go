package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io/ioutil"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brotherlogic/goserver"
	"github.com/brotherlogic/goserver/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/net/context"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	printclient "github.com/brotherlogic/printqueue/client"

	pb "github.com/brotherlogic/githubcard/proto"
	pbgh "github.com/brotherlogic/githubcard/proto"
	pbgs "github.com/brotherlogic/goserver/proto"
	pqpb "github.com/brotherlogic/printqueue/proto"
)

const (
	// CONFIG where we store la config
	CONFIG = "/github.com/brotherlogic/githubcard/config"
)

var (
	size = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "githubcard_config_size",
		Help: "The number of issues added per binary",
	}, []string{"elem"})
)

type silence struct {
	silence string
	origin  string
}

// GithubBridge the bridge to the github API
type GithubBridge struct {
	*goserver.GoServer
	accessCode     string
	serving        bool
	getter         httpGetter
	attempts       int
	fails          int
	added          map[string]time.Time
	addedMutex     *sync.Mutex
	issues         []*pbgh.Issue
	silencedAlerts int
	silences       []string
	blankAlerts    int
	gets           int64
	posts          int64
	issueCount     int64
	addedCount     map[string]int64
	lastIssue      time.Time
	issueLock      *sync.Mutex
	closedMutex    *sync.Mutex
	recentlyClosed map[string]time.Time
	closing        map[string]bool
	rateLimitMutex *sync.Mutex
	rateLimitUntil time.Time
	nowFn          func() time.Time
	notifyFn       func(ctx context.Context, issue *pbgh.Issue)
}

type httpGetter interface {
	Post(url string, data string) (*http.Response, error)
	Get(ctx context.Context, url string) (*http.Response, error)
	Delete(url string) (*http.Response, error)
	Patch(url string, data string) (*http.Response, error)
	Put(url string, data string) (*http.Response, error)
}

type prodHTTPGetter struct {
	accessToken string
	clog        func(context.Context, string)
}

func (h prodHTTPGetter) getClient() *http.Client {
	//ctx, cancel := utils.ManualContext("getclient", "getclient", time.Minute)
	//defer cancel()
	//return oauth2.NewClient(ctx, oauth2.StaticTokenSource(
	//	&oauth2.Token{AccessToken: h.accessToken}))
	return &http.Client{Timeout: httpClientTimeout}
}

func (h prodHTTPGetter) prepRequest(req *http.Request) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.SetBasicAuth("brotherlogic", h.accessToken)
}

func (h prodHTTPGetter) Post(url string, data string) (*http.Response, error) {
	req, err := http.NewRequest("POST", url, bytes.NewBuffer([]byte(data)))
	if err != nil {
		return nil, err
	}
	h.prepRequest(req)

	return h.getClient().Do(req)
}

func (h prodHTTPGetter) Patch(url string, data string) (*http.Response, error) {
	req, err := http.NewRequest("PATCH", url, bytes.NewBuffer([]byte(data)))
	if err != nil {
		return nil, err
	}

	h.prepRequest(req)

	return h.getClient().Do(req)
}

func (h prodHTTPGetter) Put(url string, data string) (*http.Response, error) {
	req, _ := http.NewRequest("PUT", url, bytes.NewBuffer([]byte(data)))

	h.prepRequest(req)

	return h.getClient().Do(req)
}

func (h prodHTTPGetter) Delete(url string) (*http.Response, error) {
	req, _ := http.NewRequest("DELETE", url, bytes.NewBuffer([]byte{}))

	h.prepRequest(req)

	return h.getClient().Do(req)
}

func (h prodHTTPGetter) Get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	h.prepRequest(req)

	return h.getClient().Do(req)
}

// Init a record getter
func Init() *GithubBridge {
	s := &GithubBridge{
		GoServer:   &goserver.GoServer{},
		serving:    true,
		getter:     prodHTTPGetter{},
		attempts:   0,
		fails:      0,
		added:      make(map[string]time.Time),
		addedMutex: &sync.Mutex{},
		addedCount:     make(map[string]int64),
		issueLock:      &sync.Mutex{},
		closedMutex:    &sync.Mutex{},
		recentlyClosed: make(map[string]time.Time),
		closing:        make(map[string]bool),
		rateLimitMutex: &sync.Mutex{},
	}
	return s
}

// DoRegister does RPC registration
func (b *GithubBridge) DoRegister(server *grpc.Server) {
	pbgh.RegisterGithubServer(server, b)
}

// ReportHealth alerts if we're not healthy
func (b GithubBridge) ReportHealth() bool {
	return true
}

func (b *GithubBridge) saveIssues(ctx context.Context, config *pbgh.Config) error {
	if config.GetExternalIP() == "" {
		b.CtxLog(ctx, "Save IP")
		return fmt.Errorf("cannot save config without external IP")
	}

	// Don't keep closed issues for more than 24 hours
	var nissues []*pbgh.Issue
	for _, issue := range config.GetIssues() {
		if issue.State != pbgh.Issue_CLOSED || time.Since(time.Unix(issue.GetDateAdded(), 0)) < time.Hour*24 {
			nissues = append(nissues, issue)
		}

		if issue.GetUid() == 0 {
			issue.Uid = time.Now().UnixNano()
		}
	}
	config.Issues = nissues

	b.metrics(config)
	return b.KSclient.Save(ctx, CONFIG, config)
}

func (b *GithubBridge) readIssues(ctx context.Context) (*pbgh.Config, error) {
	config := &pbgh.Config{}
	data, _, err := b.KSclient.Read(ctx, CONFIG, config)
	if err != nil {
		return nil, err
	}
	config = data.(*pbgh.Config)

	size.With(prometheus.Labels{"elem": "silences"}).Set(float64(len(config.GetSilences())))
	size.With(prometheus.Labels{"elem": "jobs"}).Set(float64(len(config.GetJobsOfInterest())))
	size.With(prometheus.Labels{"elem": "issues"}).Set(float64(len(config.GetIssues())))
	size.With(prometheus.Labels{"elem": "mapping"}).Set(float64(len(config.GetTitleToIssue())))

	if len(config.GetJobsOfInterest()) == 0 {
		b.RaiseIssue("No Interesting Jobs", "Github reciever is reporting no jobs")
	}

	if config.ExternalIP == "" {
		b.RaiseIssue("Missing ext", fmt.Sprintf("The external IP is missing?"))
	}

	if config.GetTitleToIssue() == nil {
		config.TitleToIssue = make(map[string]string)
	}
	mapSize.Set(float64(len(config.GetTitleToIssue())))

	var nissues []*pb.Issue
	for _, issue := range config.GetIssues() {
		if issue.GetDateAdded() == 0 {
			issue.DateAdded = time.Now().Unix()
		}

		if issue.GetNumber() > 0 {
			nissues = append(nissues, issue)
		}
	}
	config.Issues = nissues

	b.metrics(config)

	return config, nil
}

// Shutdown shuts down the server
func (b *GithubBridge) Shutdown(ctx context.Context) error {
	return nil
}

// Mote promotes this server
func (b *GithubBridge) Mote(ctx context.Context, master bool) error {
	return nil
}

// GetState gets the state of the server
func (b *GithubBridge) GetState() []*pbgs.State {
	return []*pbgs.State{}
}

const (
	wait                      = 5 * time.Minute // Wait five minute between runs
	defaultRateLimitBackoff   = time.Minute
	recentCloseTTL            = 10 * time.Minute
	httpClientTimeout         = 30 * time.Second
	hardSyncInterval          = time.Hour
	rateLimitSafetyBuffer     = 5 * time.Second
	missingResetFallbackDelay = 5 * time.Minute
)

type rateLimitError struct {
	ResetAt    time.Time
	HasReset   bool
	StatusCode int
	Body       string
}

func (e *rateLimitError) Error() string {
	if e == nil {
		return "github rate limit exceeded"
	}
	if e.HasReset {
		return fmt.Sprintf("github rate limit exceeded (status %d, reset %s): %s", e.StatusCode, e.ResetAt.UTC().Format(time.RFC3339), e.Body)
	}
	return fmt.Sprintf("github rate limit exceeded (status %d): %s", e.StatusCode, e.Body)
}

func (b *GithubBridge) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn()
	}
	return time.Now()
}

func (b *GithubBridge) rateLimitDelay(rlErr *rateLimitError) time.Duration {
	now := b.now()
	if rlErr != nil && rlErr.HasReset && rlErr.ResetAt.After(now) {
		return rlErr.ResetAt.Sub(now) + rateLimitSafetyBuffer
	}
	return missingResetFallbackDelay
}

func parseRateLimitResetHeader(resp *http.Response, now time.Time) (time.Time, bool) {
	if resp == nil {
		return time.Time{}, false
	}

	var resetAt time.Time
	consider := func(candidate time.Time) {
		if candidate.After(now) && candidate.After(resetAt) {
			resetAt = candidate
		}
	}

	if retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After")); retryAfter != "" {
		if secs, err := strconv.ParseInt(retryAfter, 10, 64); err == nil && secs > 0 {
			consider(now.Add(time.Duration(secs) * time.Second))
		} else if parsedTime, err := http.ParseTime(retryAfter); err == nil {
			consider(parsedTime)
		}
	}

	if resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusTooManyRequests ||
		strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" {
		if resetHdr := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); resetHdr != "" {
			if epoch, err := strconv.ParseInt(resetHdr, 10, 64); err == nil && epoch > 0 {
				consider(time.Unix(epoch, 0))
			}
		}
	}

	if !resetAt.IsZero() {
		return resetAt, true
	}

	return time.Time{}, false
}

func parseRateLimitReset(resp *http.Response, now time.Time) (time.Time, bool) {
	if resp == nil {
		return time.Time{}, false
	}

	if resetAt, ok := parseRateLimitResetHeader(resp, now); ok {
		return resetAt, true
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return now.Add(defaultRateLimitBackoff), true
	}

	return time.Time{}, false
}

func isRateLimitResponse(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode == http.StatusForbidden {
		if strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
			strings.TrimSpace(resp.Header.Get("Retry-After")) != "" ||
			strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")) != "" ||
			strings.Contains(strings.ToLower(string(body)), "rate limit") {
			return true
		}
	}
	return false
}

func (b *GithubBridge) isRateLimited() (time.Time, bool) {
	if b.rateLimitMutex == nil {
		return time.Time{}, false
	}
	b.rateLimitMutex.Lock()
	defer b.rateLimitMutex.Unlock()
	if b.rateLimitUntil.After(b.now()) {
		return b.rateLimitUntil, true
	}
	return time.Time{}, false
}

func (b *GithubBridge) setRateLimitUntil(until time.Time) {
	if b.rateLimitMutex == nil {
		return
	}
	b.rateLimitMutex.Lock()
	defer b.rateLimitMutex.Unlock()
	if until.After(b.rateLimitUntil) {
		b.rateLimitUntil = until
	}
}

func (b *GithubBridge) postURL(url string, data string) (*http.Response, error) {
	b.posts++
	return b.getter.Post(url, data)
}

func (b *GithubBridge) patchURL(url string, data string) (*http.Response, error) {
	if until, limited := b.isRateLimited(); limited {
		return nil, status.Errorf(codes.ResourceExhausted, "github rate limit active until %s", until.UTC().Format(time.RFC3339))
	}

	b.posts++
	resp, err := b.getter.Patch(url, data)
	if err != nil || resp == nil {
		return resp, err
	}

	if until, ok := parseRateLimitReset(resp, b.now()); ok {
		b.setRateLimitUntil(until)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != 0 {
		var body []byte
		if resp.Body != nil {
			defer resp.Body.Close()
			body, _ = ioutil.ReadAll(resp.Body)
		}

		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, status.Errorf(codes.NotFound, "patch returned %v -> %v", resp.StatusCode, string(body))
		case http.StatusForbidden, http.StatusTooManyRequests:
			return nil, status.Errorf(codes.ResourceExhausted, "patch returned %v -> %v", resp.StatusCode, string(body))
		default:
			return nil, fmt.Errorf("patch returned %v -> %v", resp.StatusCode, string(body))
		}
	}

	return resp, nil
}

func (b *GithubBridge) putURL(url string, data string) (*http.Response, error) {
	b.posts++
	return b.getter.Put(url, data)
}

func (b *GithubBridge) deleteURL(url string) (*http.Response, error) {
	b.posts++
	return b.getter.Delete(url)
}

func (b *GithubBridge) visitURLWithHeaders(ctx context.Context, url string) (string, http.Header, error) {
	b.gets++

	resp, err := b.getter.Get(ctx, url)
	if err != nil {
		return "", nil, err
	}
	if resp == nil {
		return "", nil, fmt.Errorf("empty response for %s", url)
	}

	var body []byte
	if resp.Body != nil {
		defer resp.Body.Close()
		body, err = ioutil.ReadAll(resp.Body)
		if err != nil {
			return "", resp.Header, err
		}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != 0 {
		if resp.StatusCode == http.StatusNotFound {
			return string(body), resp.Header, status.Errorf(codes.NotFound, "Non 200 return (%v) -> %v", resp.StatusCode, string(body))
		}
		if isRateLimitResponse(resp, body) {
			resetAt, hasReset := parseRateLimitResetHeader(resp, b.now())
			return string(body), resp.Header, &rateLimitError{
				ResetAt:    resetAt,
				HasReset:   hasReset,
				StatusCode: resp.StatusCode,
				Body:       string(body),
			}
		}
		return string(body), resp.Header, fmt.Errorf("Non 200 return (%v) -> %v", resp.StatusCode, string(body))
	}

	return string(body), resp.Header, nil
}

func (b *GithubBridge) visitURL(ctx context.Context, url string) (string, bool, error) {
	body, headers, err := b.visitURLWithHeaders(ctx, url)
	if err != nil {
		return body, false, err
	}
	return body, len(headers["Link"]) >= 1, nil
}

// Project is a project in the github world
type Project struct {
	Name string
}

// AmRequest milestone request
type AmRequest struct {
	Title       string `json:"title"`
	State       string `json:"state"`
	Description string `json:"description"`
}

// AmResponse milestone add response
type AmResponse struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
}

func (b *GithubBridge) getMilestoneLocal(ctx context.Context, repo, title string) (int, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/milestones", repo)

	resp, err := b.getter.Get(ctx, urlv)

	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	rb, _ := ioutil.ReadAll(resp.Body)

	if resp.StatusCode != 200 && resp.StatusCode != 0 {
		return -1, fmt.Errorf("Unable to get milestones: %v->%v", resp.StatusCode, string(rb))
	}

	var amresponse []AmResponse
	err = json.Unmarshal([]byte(rb), &amresponse)
	if err != nil {
		return -1, err
	}

	for _, amresp := range amresponse {
		if amresp.Title == title {
			return amresp.Number, nil
		}
	}

	return -1, fmt.Errorf("cannot locate the milestone (%v)", title)
}

func (b *GithubBridge) createMilestoneLocal(ctx context.Context, repo, title, state, description string) (int, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/milestones", repo)

	payload := &AmRequest{Title: title, State: state, Description: description}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return -1, err
	}

	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return -1, err
	}

	// Possible double add
	if resp.StatusCode == 422 {
		return b.getMilestoneLocal(ctx, repo, title)
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		defer resp.Body.Close()
		rb, _ := ioutil.ReadAll(resp.Body)

		return -1, fmt.Errorf("Unable to add milestone: %v -> %v", resp.StatusCode, string(rb))
	}

	defer resp.Body.Close()
	rb, _ := ioutil.ReadAll(resp.Body)

	var amresponse *AmResponse
	err = json.Unmarshal([]byte(rb), &amresponse)
	if err != nil {
		return -1, err
	}

	return amresponse.Number, err
}

// UmRequest milestone request
type UmRequest struct {
	State string `json:"state"`
}

func (b *GithubBridge) updateMilestoneLocal(ctx context.Context, repo string, number int32, state string) error {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/milestones/%v", repo, number)

	payload := &UmRequest{State: state}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		return fmt.Errorf("UNable to update milestone: %v", resp.StatusCode)
	}

	return err
}

// PRequest pull request
type PRequest struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
}

type Labels struct {
	Labels []string `json:"labels"`
}

type PResponse struct {
	number int32 `json:number`
}

func (b *GithubBridge) createPullRequestLocal(ctx context.Context, job, branch, title string) (int32, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls", job)

	payload := &PRequest{Title: title, Head: branch, Base: "master", Body: "Auto created pull request"}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return -1, err
	}

	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return -1, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		defer resp.Body.Close()
		body, err := ioutil.ReadAll(resp.Body)
		respstr := ""
		if err != nil {
			respstr = fmt.Sprintf("%v", err)
		} else {
			respstr = fmt.Sprintf("%v", string(body))
		}

		if resp.StatusCode == 422 {
			return b.createPullRequestMainLocal(ctx, job, branch, title)
		}

		return -1, fmt.Errorf("UNable to build pull request: %v -> %v", resp.StatusCode, respstr)
	}

	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)

	if err != nil {
		return -1, err
	}

	presp := &PResponse{}
	err = json.Unmarshal(body, presp)

	return presp.number, err
}

func (b *GithubBridge) createPullRequestMainLocal(ctx context.Context, job, branch, title string) (int32, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls", job)

	payload := &PRequest{Title: title, Head: branch, Base: "main", Body: "Auto created pull request"}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return -1, err
	}

	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return -1, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		defer resp.Body.Close()
		body, err := ioutil.ReadAll(resp.Body)
		respstr := ""
		if err != nil {
			respstr = fmt.Sprintf("%v", err)
		} else {
			respstr = fmt.Sprintf("%v", string(body))
		}

		if resp.StatusCode == 422 {
			b.CtxLog(ctx, fmt.Sprintf("Trying to create PR with access token: %v", b.accessCode))
		}

		return -1, fmt.Errorf("UNable to build pull request: %v -> %v", resp.StatusCode, respstr)
	}

	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)

	if err != nil {
		return -1, err
	}

	presp := &PResponse{}
	err = json.Unmarshal(body, presp)

	return presp.number, err
}

func (b *GithubBridge) addLabel(ctx context.Context, job, branch, title string, number int32, label string) error {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls/%v/labels", job, number)

	payload := &Labels{Labels: []string{"automerge"}}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		return fmt.Errorf("Unable to set label: %v", resp.StatusCode)
	}

	defer resp.Body.Close()
	ioutil.ReadAll(resp.Body)

	return nil
}

type commit struct {
	Sha string `json:"sha"`
}

type prr struct {
	State string `json:"state"`
}

func (b *GithubBridge) getPullRequestLocal(ctx context.Context, job string, pullNumber int32) (*pbgh.PullResponse, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls/%v/commits", job, pullNumber)
	body, _, err := b.visitURL(ctx, urlv)
	if err != nil {
		return nil, err
	}

	var data []*commit
	err = json.Unmarshal([]byte(body), &data)
	if err != nil {
		return nil, err
	}

	urlv = fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls/%v", job, pullNumber)
	body, _, err = b.visitURL(ctx, urlv)
	if err != nil {
		return nil, err
	}

	var prdata *prr
	err = json.Unmarshal([]byte(body), &prdata)
	if err != nil {
		return nil, err
	}

	return &pbgh.PullResponse{NumberOfCommits: int32(len(data)), IsOpen: prdata.State == "open"}, nil
}

type closePayload struct {
	Sha string `json:"sha"`
}

func (b *GithubBridge) closePullRequestLocal(ctx context.Context, job string, pullNumber int32, sha string) (*pbgh.CloseResponse, error) {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/pulls/%v/merge", job, pullNumber)

	payload := closePayload{Sha: sha}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	resp, err := b.putURL(urlv, string(bytes))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return nil, fmt.Errorf("Error closing pull request: %v", resp.StatusCode)
	}

	return &pbgh.CloseResponse{}, nil
}

func (b *GithubBridge) deleteBranchLocal(ctx context.Context, job string, branchName string) error {
	urlv := fmt.Sprintf("https://api.github.com/repos/brotherlogic/%v/git/refs/heads/%v", job, branchName)

	_, err := b.deleteURL(urlv)
	return err
}

// Payload for sending to github
type Payload struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Assignee string `json:"assignee"`
}

// PayloadWithMilestone same as above but with a milestone field.
type PayloadWithMilestone struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Assignee  string `json:"assignee"`
	Milestone int    `json:"milestone"`
}

type ClosePayload struct {
	State string `json:"state"`
}

func (b *GithubBridge) DeleteIssueLocal(ctx context.Context, owner string, issue *pbgh.Issue) error {
	if issue == nil || issue.GetNumber() <= 0 || issue.GetService() == "" {
		return nil
	}

	payload := ClosePayload{State: "closed"}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := b.patchURL(fmt.Sprintf("https://api.github.com/repos/%v/%v/issues/%v", owner, issue.GetService(), issue.GetNumber()), string(bytes))
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if err == nil && issue.GetPrintId() != "" {
		_, err := printclient.NewPrintQueueClient(ctx)
		if err == nil {
			//client.(ctx, &prpb.ClearRequest{Uid: issue.GetPrintId()})
		}
	}
	return err
}

// AddIssueLocal adds an issue
func (b *GithubBridge) AddIssueLocal(ctx context.Context, owner, repo, title, body string, milestone int, printIm, print bool, config *pbgh.Config) ([]byte, string, error) {
	b.attempts++
	pid := ""

	payload := Payload{Title: title, Body: body, Assignee: owner}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return nil, pid, err
	}

	if milestone > 0 {
		payload := PayloadWithMilestone{Title: title, Body: body, Assignee: owner, Milestone: milestone}
		bytes, err = json.Marshal(payload)
		if err != nil {
			return nil, pid, err
		}

	}

	urlv := "https://api.github.com/repos/" + owner + "/" + repo + "/issues"
	resp, err := b.postURL(urlv, string(bytes))
	if err != nil {
		return nil, pid, err
	}

	defer resp.Body.Close()
	rb, _ := ioutil.ReadAll(resp.Body)

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 0 {
		if resp.StatusCode == 404 {
			return rb, pid, status.Errorf(codes.NotFound, "POST error: %v -> %v", resp.StatusCode, string(rb))
		}
		return rb, pid, fmt.Errorf("POST error: %v -> %v", resp.StatusCode, string(rb))
	}

	if print {
		// Best effort print
		pclient, err := printclient.NewPrintQueueClient(ctx)
		if err == nil {
			if resp.StatusCode != 201 {
				resp, err := pclient.Print(ctx, &pqpb.PrintRequest{Destination: pqpb.Destination_DESTINATION_RECEIPT, Lines: []string{fmt.Sprintf("%v: %v", resp.StatusCode, title)}, Origin: "github"}) //, Override: printIm})
				if err == nil {
					pid = resp.GetId()
				}
			} else {
				resp, err := pclient.Print(ctx, &pqpb.PrintRequest{Destination: pqpb.Destination_DESTINATION_RECEIPT, Lines: []string{fmt.Sprintf("%v", title), "\n", fmt.Sprintf("%v", body)}, Origin: "github"}) //, Override: printIm})
				if err == nil {
					pid = resp.GetId()
				}
			}
		}
	}

	return rb, pid, nil
}

func hash(s string) int32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	return int32(h.Sum32())
}

type singleIssueResponse struct {
	Title string  `json:"title"`
	Body  *string `json:"body"`
	State string  `json:"state"`
}

// GetIssueLocal Gets github issues for a given project
func (b *GithubBridge) GetIssueLocal(ctx context.Context, owner string, project string, number int) (*pbgh.Issue, error) {
	urlv := "https://api.github.com/repos/" + owner + "/" + project + "/issues/" + strconv.Itoa(number)
	body, _, err := b.visitURL(ctx, urlv)

	if err != nil {
		return nil, err
	}

	var resp singleIssueResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, err
	}

	if resp.Title == "" {
		b.RaiseIssue("Bad parse", fmt.Sprintf("Bad parse %v", body))
	}

	rbody := ""
	if resp.Body != nil {
		rbody = *resp.Body
	}

	var state pbgh.Issue_IssueState
	switch resp.State {
	case "open":
		state = pbgh.Issue_OPEN
	case "closed":
		state = pbgh.Issue_CLOSED
	default:
		return nil, fmt.Errorf("unexpected issue state %q for %s/%s#%d", resp.State, owner, project, number)
	}

	return &pbgh.Issue{
		Number:  int32(number),
		Service: project,
		Title:   resp.Title,
		Body:    rbody,
		State:   state,
	}, nil
}

func (b *GithubBridge) cleanAdded(ctx context.Context) error {
	b.addedMutex.Lock()
	defer b.addedMutex.Unlock()
	for k, t := range b.added {
		if time.Now().Sub(t) > time.Minute {
			delete(b.added, k)
		}
	}

	return nil
}

// pruneTitleToIssue removes TitleToIssue entries whose target issue is no longer
// open in config.Issues, avoiding per-issue GitHub API calls.
func pruneTitleToIssue(config *pbgh.Config) bool {
	if len(config.GetTitleToIssue()) == 0 {
		return false
	}

	openIssues := make(map[string]struct{}, len(config.GetIssues()))
	for _, issue := range config.GetIssues() {
		if issue.GetState() != pbgh.Issue_CLOSED && issue.GetNumber() > 0 {
			key := fmt.Sprintf("%v/%v", issue.GetService(), issue.GetNumber())
			openIssues[key] = struct{}{}
		}
	}

	pruned := false
	for title, issueKey := range config.GetTitleToIssue() {
		if _, ok := openIssues[issueKey]; !ok {
			delete(config.TitleToIssue, title)
			pruned = true
		}
	}

	mapSize.Set(float64(len(config.GetTitleToIssue())))
	size.With(prometheus.Labels{"elem": "mapping"}).Set(float64(len(config.GetTitleToIssue())))
	return pruned
}

func (b *GithubBridge) hardSync() time.Duration {
	sctx, scancel := utils.ManualContext("githubs", time.Hour)
	defer scancel()

	config, err := b.readIssues(sctx)
	if err != nil {
		b.CtxLog(sctx, fmt.Sprintf("Unable to read issues: %v", err))
		return hardSyncInterval
	}

	// Pull all open issues across all pages
	exissues, err := b.GetIssues(sctx)
	if err != nil {
		var rlErr *rateLimitError
		if errors.As(err, &rlErr) {
			delay := b.rateLimitDelay(rlErr)
			b.CtxLog(sctx, fmt.Sprintf("Rate limited during hardSync GetIssues (reset=%v, hasReset=%v); deferring next sync by %v: %v", rlErr.ResetAt, rlErr.HasReset, delay, err))
			return delay
		}
		b.CtxLog(sctx, fmt.Sprintf("Unable to pull issues in hardSync: %v", err))
		return hardSyncInterval
	}

	adjust := false
	existing := make(map[string]*pbgh.Issue, len(config.GetIssues()))
	for _, is := range config.GetIssues() {
		existing[issueKey(is.GetService(), is.GetNumber())] = is
	}

	for _, issue := range exissues {
		key := issueKey(issue.GetService(), issue.GetNumber())
		if is, ok := existing[key]; ok {
			if is.DateAdded == 0 && issue.GetDateAdded() > 0 {
				is.DateAdded = issue.GetDateAdded()
				adjust = true
			}
			continue
		}

		adjust = true
		issue.Uid = b.now().UnixNano()
		config.Issues = append(config.Issues, issue)
		existing[key] = issue
	}

	openSet := make(map[string]struct{}, len(exissues))
	for _, issue := range exissues {
		openSet[issueKey(issue.GetService(), issue.GetNumber())] = struct{}{}
	}

	for _, is := range config.GetIssues() {
		if is.GetNumber() <= 0 {
			if is.State != pbgh.Issue_CLOSED {
				is.State = pbgh.Issue_CLOSED
				adjust = true
			}
			continue
		}

		key := issueKey(is.GetService(), is.GetNumber())
		if _, ok := openSet[key]; !ok && is.State != pbgh.Issue_CLOSED {
			issue, err := b.GetIssueLocal(sctx, "brotherlogic", is.GetService(), int(is.GetNumber()))
			if err != nil {
				var rlErr *rateLimitError
				if errors.As(err, &rlErr) {
					delay := b.rateLimitDelay(rlErr)
					b.CtxLog(sctx, fmt.Sprintf("Rate limited verifying issue %s/%d (reset=%v, hasReset=%v); aborting hardSync without saving and deferring by %v: %v", is.GetService(), is.GetNumber(), rlErr.ResetAt, rlErr.HasReset, delay, err))
					return delay
				}
				if status.Code(err) == codes.NotFound {
					b.CtxLog(sctx, fmt.Sprintf("Issue %s/%d not found on GitHub; marking closed: %v", is.GetService(), is.GetNumber(), err))
					is.State = pbgh.Issue_CLOSED
					adjust = true
					continue
				}
				b.CtxLog(sctx, fmt.Sprintf("Transient error verifying issue %s/%d; leaving state unchanged: %v", is.GetService(), is.GetNumber(), err))
				continue
			}
			if is.State != issue.GetState() {
				is.State = issue.GetState()
				adjust = true
			}
		}
	}

	if pruneTitleToIssue(config) {
		adjust = true
	}

	if adjust {
		if err := b.saveIssues(sctx, config); err != nil {
			b.CtxLog(sctx, fmt.Sprintf("Save failure in hardSync: %v", err))
			return hardSyncInterval
		}
	}

	return hardSyncInterval
}

func main() {
	var token = flag.String("token", "", "The token to use to auth")
	var external = flag.String("external", "", "External IP")
	flag.Parse()

	b := Init()
	b.PrepServer("githubcard")
	b.Register = b

	if len(*token) > 0 {
		ctx, cancel := utils.ManualContext("ghc", time.Minute)
		err := b.Save(ctx, "/github.com/brotherlogic/githubcard/token", &pbgh.Token{Token: *token})
		fmt.Printf("Saved: %v\n", err)
		cancel()
		return
	}

	err := b.RegisterServerV2(false)
	if err != nil {
		return
	}

	ctx, cancel := utils.ManualContext("githubs", time.Minute)
	m, _, err := b.Read(ctx, "/github.com/brotherlogic/githubcard/token", &pbgh.Token{})
	if err != nil {
		b.CtxLog(ctx, "Token1")
		log.Fatalf("Error reading token: %v", err)
	}
	if len(m.(*pbgh.Token).GetToken()) == 0 {
		b.CtxLog(ctx, "Token2")
		log.Fatalf("Error reading token: %v", m)
	}
	b.accessCode = m.(*pbgh.Token).GetToken()
	b.CtxLog(ctx, fmt.Sprintf("Read token: %v -> %v", m, b.accessCode))
	cancel()

	if len(*external) > 0 {
		ctx, cancel := utils.ManualContext("githubc", time.Minute)
		defer cancel()
		config := &pbgh.Config{}
		data, _, err := b.KSclient.Read(ctx, CONFIG, config)
		if err != nil {
			b.CtxLog(ctx, fmt.Sprintf("Read config: %v", err))
			log.Fatalf("%v", err)
		}
		tconfig := data.(*pbgh.Config)
		tconfig.ExternalIP = *external
		fmt.Printf("SAVED = %v\n", b.KSclient.Save(ctx, CONFIG, tconfig))
	} else {
		b.getter = &prodHTTPGetter{accessToken: b.accessCode, clog: b.CtxLog}

		// Clean out the config before serving
		cctx, ccancel := utils.ManualContext("githubs", time.Hour)
		config, err := b.readIssues(cctx)
		if err != nil {
			b.CtxLog(cctx, fmt.Sprintf("Bad read: %v", err))
			log.Fatalf("Bad read: %v", err)
		}
		if pruneTitleToIssue(config) {
			b.saveIssues(cctx, config)
		}

		ccancel()
		sctx, scancel := utils.ManualContext("githubs", time.Hour)
		defer scancel()

		go func() {
			for {
				delay := b.hardSync()
				time.Sleep(delay)
			}
		}()

		b.CtxLog(sctx, fmt.Sprintf("Serving!"))
		err = b.Serve()
		if err != nil {
			b.DLog(sctx, fmt.Sprintf("Unable to serve: %v", err))
		}
	}
}
