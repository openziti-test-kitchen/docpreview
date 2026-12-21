package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/scm"
)

// runPayload is the subset of a workflow run that nfpreview reads. The REST API's
// GET /repos/{owner}/{repo}/actions/runs/{id} and the workflow_run webhook's workflow_run object
// have the same shape.
type runPayload struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	HeadBranch   string `json:"head_branch"`
	HeadSHA      string `json:"head_sha"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	HTMLURL      string `json:"html_url"`
	PullRequests []struct {
		Number int `json:"number"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_requests"`
	HeadRepository *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// pullRequest turns a run into the pull request it ran for.
//
// A run from a fork has an empty pull_requests list, because GitHub only fills it for a head in
// the base repository. That is refused rather than matched up some other way: nfpreview does not
// build forks, so there is no preview to attach a report to.
func (p runPayload) pullRequest(repo model.Repo, installationID int64) (model.PullRequest, scm.WorkflowRun, error) {
	run := scm.WorkflowRun{
		ID: p.ID, Path: p.Path, Status: p.Status, Conclusion: p.Conclusion, HTMLURL: p.HTMLURL,
	}
	if p.HeadRepository == nil || !strings.EqualFold(p.HeadRepository.FullName, repo.Slug()) {
		return model.PullRequest{}, run, fmt.Errorf("run %d is not from %s itself", p.ID, repo.Slug())
	}
	if len(p.PullRequests) == 0 {
		return model.PullRequest{}, run, fmt.Errorf("run %d is for no pull request", p.ID)
	}
	if p.HeadSHA == "" || p.HeadBranch == "" {
		return model.PullRequest{}, run, fmt.Errorf("run %d has no head commit", p.ID)
	}
	pr := model.PullRequest{
		Repo:           repo,
		Number:         p.PullRequests[0].Number,
		Branch:         p.HeadBranch,
		HeadSHA:        p.HeadSHA,
		BaseBranch:     p.PullRequests[0].Base.Ref,
		InstallationID: installationID,
	}
	return pr, run, nil
}

// workflowRunEvent turns a completed workflow_run delivery into an EventRun.
//
// Only "completed" matters: "requested" and "in_progress" carry no conclusion and no finished
// artifacts.
func (c *Client) workflowRunEvent(body []byte, delivery string) ([]scm.Event, error) {
	var p struct {
		Action      string     `json:"action"`
		WorkflowRun runPayload `json:"workflow_run"`
		Repository  struct {
			Name  string `json:"name"`
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
			CloneURL string `json:"clone_url"`
		} `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("parsing workflow_run payload: %w", err)
	}
	if p.Action != "completed" {
		return nil, nil
	}
	repo := model.Repo{
		Platform: model.PlatformGitHub,
		Owner:    p.Repository.Owner.Login,
		Name:     p.Repository.Name,
		CloneURL: p.Repository.CloneURL,
	}
	pr, run, err := p.WorkflowRun.pullRequest(repo, p.Installation.ID)
	if err != nil {
		c.log.Debug("ignoring workflow run", "reason", err, "delivery", delivery)
		return nil, nil
	}
	return []scm.Event{{Kind: scm.EventRun, PR: pr, Run: &run, Delivery: delivery}}, nil
}

// WorkflowRun looks a run up through the API.
//
// This is what makes a report request that did not come from GitHub safe to act on: the caller
// names a repository and a run ID, and everything else, from the pull request to the commit,
// comes from GitHub.
func (c *Client) WorkflowRun(ctx context.Context, repo model.Repo, runID int64) (model.PullRequest, scm.WorkflowRun, error) {
	installationID, err := c.installationFor(ctx, repo)
	if err != nil {
		return model.PullRequest{}, scm.WorkflowRun{}, err
	}
	var p runPayload
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d", repo.Owner, repo.Name, runID)
	if err := c.do(ctx, installationID, http.MethodGet, path, nil, &p); err != nil {
		return model.PullRequest{}, scm.WorkflowRun{}, err
	}
	if repo.CloneURL == "" {
		repo.CloneURL = fmt.Sprintf("https://github.com/%s/%s.git", repo.Owner, repo.Name)
	}
	return p.pullRequest(repo, installationID)
}

// RepoFile reads one file at a commit through the contents API.
func (c *Client) RepoFile(ctx context.Context, pr model.PullRequest, ref, path string) ([]byte, error) {
	installationID, err := c.installationOf(ctx, pr)
	if err != nil {
		return nil, err
	}
	var body struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	p := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
		pr.Repo.Owner, pr.Repo.Name, path, url.QueryEscape(ref))
	if err := c.do(ctx, installationID, http.MethodGet, p, nil, &body); err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if body.Encoding != "base64" {
		return nil, fmt.Errorf("%s at %s: unexpected encoding %q", path, ref, body.Encoding)
	}
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(body.Content, "\n", ""))
}

// artifactDownloadTimeout bounds one artifact download. The API client's own 30 seconds is for
// small JSON answers, and a report full of screenshots is tens of megabytes.
const artifactDownloadTimeout = 5 * time.Minute

// DownloadArtifact finds the run's artifact by name and copies its zip to w.
//
// GitHub answers the zip request with a redirect to a short-lived blob storage URL. That URL is
// itself the credential, so it is fetched without the installation token: the token is for
// api.github.com and has no business going to a storage host.
func (c *Client) DownloadArtifact(ctx context.Context, pr model.PullRequest, runID int64, name string,
	w io.Writer, limit int64) (bool, error) {
	installationID, err := c.installationOf(ctx, pr)
	if err != nil {
		return false, err
	}

	var list struct {
		Artifacts []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Size    int64  `json:"size_in_bytes"`
			Expired bool   `json:"expired"`
		} `json:"artifacts"`
	}
	p := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/artifacts?name=%s",
		pr.Repo.Owner, pr.Repo.Name, runID, url.QueryEscape(name))
	if err := c.do(ctx, installationID, http.MethodGet, p, nil, &list); err != nil {
		return false, err
	}
	var id int64
	for _, a := range list.Artifacts {
		if a.Name != name || a.Expired {
			continue
		}
		if a.Size > limit {
			return true, fmt.Errorf("artifact %q is %d bytes, over the %d byte limit", name, a.Size, limit)
		}
		id = a.ID
	}
	if id == 0 {
		return false, nil
	}

	location, err := c.artifactLocation(ctx, installationID, pr.Repo, id)
	if err != nil {
		return true, err
	}

	ctx, cancel := context.WithTimeout(ctx, artifactDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return true, err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return true, fmt.Errorf("downloading artifact %q: %w", name, redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("downloading artifact %q: %s", name, resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return true, fmt.Errorf("downloading artifact %q: %w", name, redactURLError(err))
	}
	if n > limit {
		return true, fmt.Errorf("artifact %q is over the %d byte limit", name, limit)
	}
	return true, nil
}

// artifactLocation asks for the artifact's zip and returns where GitHub redirects to, without
// following it.
func (c *Client) artifactLocation(ctx context.Context, installationID int64, repo model.Repo, id int64) (string, error) {
	token, err := c.auth.installationToken(ctx, installationID)
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/repos/%s/%s/actions/artifacts/%d/zip", c.cfg.APIBase, repo.Owner, repo.Name, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)

	noFollow := &http.Client{
		Timeout:   30 * time.Second,
		Transport: c.http.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting artifact %d: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusTemporaryRedirect {
		return "", fmt.Errorf("requesting artifact %d: %w", id, errorFromResponse(resp))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("requesting artifact %d: GitHub sent no download location", id)
	}
	if u, err := url.Parse(loc); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("requesting artifact %d: unusable download location", id)
	}
	return loc, nil
}

// redactURLError drops the URL from a transport error. The blob URL carries a signature that works
// as a credential until it expires, and errors end up in logs.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
