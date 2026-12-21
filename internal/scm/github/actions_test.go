package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/netfoundry/docpreview/internal/model"
	"github.com/netfoundry/docpreview/internal/scm"
)

func workflowRunPayload(action, headRepo string, prs string) string {
	return `{
  "action": "` + action + `",
  "workflow_run": {
    "id": 555, "path": ".github/workflows/visual-regression.yml",
    "head_branch": "feature", "head_sha": "abc123", "status": "completed", "conclusion": "failure",
    "html_url": "https://github.com/acme/docs/actions/runs/555",
    "pull_requests": ` + prs + `,
    "head_repository": {"full_name": "` + headRepo + `"}
  },
  "repository": {"name": "docs", "owner": {"login": "acme"}, "clone_url": "https://github.com/acme/docs.git"},
  "installation": {"id": 999}
}`
}

const onePR = `[{"number": 42, "base": {"ref": "main"}}]`

func TestWorkflowRunCompletedIsARunEvent(t *testing.T) {
	c := testClient()
	body := []byte(workflowRunPayload("completed", "acme/docs", onePR))
	events, err := c.VerifyWebhook(context.Background(), headers("workflow_run", sign(body)), body)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != scm.EventRun {
		t.Fatalf("events = %+v", events)
	}
	ev := events[0]
	if ev.PR.Number != 42 || ev.PR.HeadSHA != "abc123" || ev.PR.Branch != "feature" || ev.PR.InstallationID != 999 {
		t.Errorf("pr = %+v", ev.PR)
	}
	if ev.Run == nil || ev.Run.ID != 555 || ev.Run.Conclusion != "failure" || ev.Run.Status != "completed" {
		t.Errorf("run = %+v", ev.Run)
	}
}

func TestWorkflowRunIgnoredWhenNotOurs(t *testing.T) {
	for name, body := range map[string]string{
		"in progress": workflowRunPayload("in_progress", "acme/docs", onePR),
		"fork":        workflowRunPayload("completed", "stranger/docs", onePR),
		"no pr":       workflowRunPayload("completed", "acme/docs", `[]`),
	} {
		t.Run(name, func(t *testing.T) {
			c := testClient()
			raw := []byte(body)
			events, err := c.VerifyWebhook(context.Background(), headers("workflow_run", sign(raw)), raw)
			if err != nil || len(events) != 0 {
				t.Fatalf("events = %+v, err = %v", events, err)
			}
		})
	}
}

func TestDownloadArtifactDropsTheTokenOnTheRedirect(t *testing.T) {
	f := newAPIFixture(t)
	var blobAuth string
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/docs/actions/runs/555/artifacts":
			if r.URL.Query().Get("name") != "report" {
				json.NewEncoder(w).Encode(map[string]any{"artifacts": []any{}})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"artifacts": []map[string]any{
				{"id": 7, "name": "report", "size_in_bytes": 3, "expired": false},
			}})
		case r.URL.Path == "/repos/acme/docs/actions/artifacts/7/zip":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_") {
				t.Errorf("zip request without the installation token")
			}
			w.Header().Set("Location", f.srv.URL+"/blob/7?sig=secret")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/blob/7":
			blobAuth = r.Header.Get("Authorization")
			w.Write([]byte("zip"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	pr := model.PullRequest{Repo: model.Repo{Owner: "acme", Name: "docs"}, Number: 42, InstallationID: 999}

	var buf bytes.Buffer
	found, err := f.client.DownloadArtifact(context.Background(), pr, 555, "report", &buf, 1<<20)
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if buf.String() != "zip" {
		t.Errorf("body = %q", buf.String())
	}
	if blobAuth != "" {
		t.Errorf("the blob request carried Authorization %q", blobAuth)
	}

	found, err = f.client.DownloadArtifact(context.Background(), pr, 555, "other", &buf, 1<<20)
	if err != nil || found {
		t.Errorf("missing artifact: found = %v, err = %v", found, err)
	}

	_, err = f.client.DownloadArtifact(context.Background(), pr, 555, "report", &buf, 2)
	if err == nil {
		t.Error("an artifact over the limit was downloaded")
	}
}

func TestRepoFileDecodesAndTreatsMissingAsNil(t *testing.T) {
	f := newAPIFixture(t)
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/docs/contents/.nfpreview.yml" && r.URL.Query().Get("ref") == "abc123" {
			json.NewEncoder(w).Encode(map[string]string{
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("reports: []\n")),
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"message":"Not Found"}`))
	}
	pr := model.PullRequest{Repo: model.Repo{Owner: "acme", Name: "docs"}, InstallationID: 999}

	got, err := f.client.RepoFile(context.Background(), pr, "abc123", ".nfpreview.yml")
	if err != nil || string(got) != "reports: []\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = f.client.RepoFile(context.Background(), pr, "def456", ".nfpreview.yml")
	if err != nil || got != nil {
		t.Fatalf("missing file: got %q, %v", got, err)
	}
}
