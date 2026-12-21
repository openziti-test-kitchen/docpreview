package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/netfoundry/docpreview/internal/preview"
)

// A report is HTML and script from a pull request's CI run, so whoever can open the pull request
// writes it. Served on the dashboard's origin as it is, its script would run with the session of
// whoever opened it, admin included. So it is served in two steps:
//
//   - /reports/<preview>/<slug>/ sits behind the login like every other dashboard path. It
//     checks the report exists and redirects to a signed address for it.
//   - /report-files/<token>/<preview>/<slug>/... serves the files to whoever holds the token,
//     under a CSP sandbox. The page gets an opaque origin: its script cannot read the dashboard's
//     cookie or call its API. A sandboxed page sends no SameSite=Lax cookie either, which is why
//     its own images and scripts are let in by the token and not by the session.
//
// The key is made at startup and kept in memory only, so a restart voids every token. Opening the
// report from the dashboard or the comment again issues a new one.

const (
	reportsRoute     = "/reports/"
	reportFilesRoute = "/report-files/"
	reportTokenTTL   = 12 * time.Hour
)

// reportCSP gives the report its own opaque origin. Scripts run, since an HTML report such as
// Playwright's is a script. Popups and downloads keep its "open trace" and attachment links working.
const reportCSP = "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-downloads; " +
	"frame-ancestors 'none'; base-uri 'none'; object-src 'none'"

// reportName matches a preview id or a report slug. Both are made by nfpreview, and neither may
// be "." or "..", which the leading character rules out.
var reportName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

type reportSigner struct{ key []byte }

func newReportSigner() *reportSigner {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("reading random bytes: " + err.Error())
	}
	return &reportSigner{key: key}
}

func (s *reportSigner) mac(previewID, slug string, exp int64) string {
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(previewID + "\n" + slug + "\n" + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s *reportSigner) token(previewID, slug string, now time.Time) string {
	exp := now.Add(reportTokenTTL).Unix()
	return strconv.FormatInt(exp, 10) + "." + s.mac(previewID, slug, exp)
}

func (s *reportSigner) valid(token, previewID, slug string, now time.Time) bool {
	expText, mac, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expText, 10, 64)
	if err != nil || now.Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(s.mac(previewID, slug, exp)))
}

// reportURL is the login-gated address of a report, under the dashboard at base. Empty base gives
// a path, which is enough for the dashboard's own page.
func reportURL(base, previewID, slug string) string {
	return strings.TrimRight(base, "/") + reportsRoute + url.PathEscape(previewID) + "/" +
		url.PathEscape(slug) + "/"
}

// openReport is GET /reports/{preview}/{slug}/{path...}. The login gate has already run.
func (i *Ingress) openReport(w http.ResponseWriter, r *http.Request) {
	previewID, slug := r.PathValue("preview"), r.PathValue("slug")
	if !reportName.MatchString(previewID) || !reportName.MatchString(slug) {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(filepath.Join(i.daemon.reportsSiteDir(previewID), slug)); err != nil {
		http.Error(w, "no such report", http.StatusNotFound)
		return
	}
	target := reportFilesRoute + i.reports.token(previewID, slug, time.Now()) + "/" + previewID + "/" +
		slug + "/" + r.PathValue("path")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

// serveReport is GET /report-files/{token}/{preview}/{slug}/{path...}, open to the token holder.
func (i *Ingress) serveReport(w http.ResponseWriter, r *http.Request) {
	token, previewID, slug := r.PathValue("token"), r.PathValue("preview"), r.PathValue("slug")
	if !reportName.MatchString(previewID) || !reportName.MatchString(slug) {
		http.NotFound(w, r)
		return
	}
	if !i.reports.valid(token, previewID, slug, time.Now()) {
		// Expired or forged. The gated address issues a fresh token after a login.
		http.Redirect(w, r, reportURL("", previewID, slug), http.StatusFound)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", reportCSP)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	prefix := reportFilesRoute + token + "/" + previewID + "/" + slug
	root := filepath.Join(i.daemon.reportsSiteDir(previewID), slug)
	http.StripPrefix(prefix, preview.Files(root)).ServeHTTP(w, r)
}
