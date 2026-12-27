package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/snapp-incubator/S3-Panel/internal/auth"
	"github.com/snapp-incubator/S3-Panel/internal/config"
	"github.com/snapp-incubator/S3-Panel/internal/control"
	"github.com/snapp-incubator/S3-Panel/internal/version"
)

// How long the console's answer to "may this person view the app" is trusted
// (the console contract's viewer check). Within viewFreshFor it is reused as is. After that the
// console is asked again; if it cannot answer, a YES no older than
// viewStaleFor still stands, to ride out a short restart, and after that the
// panel refuses.
const (
	viewFreshFor = 60 * time.Second
	viewStaleFor = 10 * time.Minute
)

// viewVerdict is what the gate decided.
type viewVerdict int

const (
	viewAllowed viewVerdict = iota
	// viewDenied: the console said this person may not view the app.
	viewDenied
	// viewUnknown: the console could not be asked, and no recent yes covers
	// the gap. Refused all the same: failing open would readmit revoked people
	// whenever the console is down.
	viewUnknown
)

// viewGate caches the console's viewer answers per person (OIDC subject).
type viewGate struct {
	ask     func(ctx context.Context, subject string) (control.Viewer, error)
	now     func() time.Time
	onError func(subject string, err error)

	mu      sync.Mutex
	answers map[string]viewAnswer
	group   singleflight.Group
}

type viewAnswer struct {
	control.Viewer
	at time.Time
}

// maxViewAnswers bounds the cache; past it, answers too old to use are swept.
const maxViewAnswers = 10000

func newViewGate(ask func(ctx context.Context, subject string) (bool, error)) *viewGate {
	return newViewerGate(func(ctx context.Context, subject string) (control.Viewer, error) {
		view, err := ask(ctx, subject)
		return control.Viewer{View: view}, err
	})
}

// newViewerGate is newViewGate for a console that also says who owns the app
// and why the answer is what it is, which the "No access" page shows.
func newViewerGate(ask func(ctx context.Context, subject string) (control.Viewer, error)) *viewGate {
	return &viewGate{ask: ask, now: time.Now, answers: map[string]viewAnswer{}}
}

// lastAnswer is the console's most recent answer about this person, if any.
func (g *viewGate) lastAnswer(subject string) (control.Viewer, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.answers[subject]
	return a.Viewer, ok
}

// check answers from the cache while it is fresh, asking the console otherwise.
func (g *viewGate) check(ctx context.Context, subject string) viewVerdict {
	if subject == "" {
		return viewDenied
	}
	g.mu.Lock()
	prior, known := g.answers[subject]
	g.mu.Unlock()
	if known && g.now().Sub(prior.at) < viewFreshFor {
		return verdictOf(prior.View)
	}
	return g.askConsole(ctx, subject, prior, known)
}

// refresh asks the console now, whatever the cache holds. Sign-in uses it, so
// a session always starts from a current answer.
func (g *viewGate) refresh(ctx context.Context, subject string) viewVerdict {
	if subject == "" {
		return viewDenied
	}
	g.mu.Lock()
	prior, known := g.answers[subject]
	g.mu.Unlock()
	return g.askConsole(ctx, subject, prior, known)
}

func (g *viewGate) askConsole(ctx context.Context, subject string, prior viewAnswer, known bool) viewVerdict {
	// One question per person at a time: the SPA fires several calls at once,
	// and they all arrive here together when the answer goes stale.
	v, err, _ := g.group.Do(subject, func() (any, error) {
		// Detached from the asker: a request that ends must not cancel the
		// answer the others are waiting on. The client's own timeout bounds it.
		viewer, err := g.ask(context.WithoutCancel(ctx), subject)
		if err == nil {
			g.store(subject, viewer)
		}
		return viewer, err
	})
	if err == nil {
		return verdictOf(v.(control.Viewer).View)
	}
	if g.onError != nil {
		g.onError(subject, err)
	}
	// The console refusing the app's own key is an answer, not an outage: an
	// admin disabled the app (its kill switch) or revoked its key. No earlier
	// yes outlives that, and the refusal is kept like a "no" for the fresh
	// window, so a disabled app does not ask again on every request.
	if refusesAppKey(err) {
		g.store(subject, control.Viewer{})
		return viewDenied
	}
	if known && prior.View && g.now().Sub(prior.at) < viewStaleFor {
		return viewAllowed
	}
	return viewUnknown
}

// refusesAppKey reports whether the console refused the app credential itself
// (401 or 403), rather than failing to answer.
func refusesAppKey(err error) bool {
	var cerr *control.Error
	return errors.As(err, &cerr) && (cerr.Status == http.StatusUnauthorized || cerr.Status == http.StatusForbidden)
}

func (g *viewGate) store(subject string, viewer control.Viewer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if len(g.answers) >= maxViewAnswers {
		for s, a := range g.answers {
			if now.Sub(a.at) >= viewStaleFor {
				delete(g.answers, s)
			}
		}
	}
	g.answers[subject] = viewAnswer{Viewer: viewer, at: now}
}

func verdictOf(view bool) viewVerdict {
	if view {
		return viewAllowed
	}
	return viewDenied
}

// panelViewDenied is the reason an API refusal carries, so the SPA can tell
// "you lost access to this app" from an ordinary 403 and reload into the
// "No access" page.
const panelViewDenied = "panel_view_denied"

// requireView refuses API calls from people the console says may not view this
// app (a no-op unless the panel integration is on). It runs after the session
// guard, which established who is asking.
func (s *Server) requireView() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		if s.view == nil {
			return next
		}
		return func(c echo.Context) error {
			session, _ := auth.SessionFrom(c)
			if s.view.check(c.Request().Context(), session.Subject) != viewAllowed {
				return c.JSON(http.StatusForbidden, map[string]string{
					"message": "you do not have access to this app",
					"reason":  panelViewDenied,
				})
			}
			return next(c)
		}
	}
}

// registerPanel joins the console when panel.enabled is on: it checks the
// settings, builds the registry client and the view gate, and starts
// registering the manifest in the background.
//
// It refuses to start on a setting the console would reject anyway, so the
// mistake surfaces at deploy time instead of as a registration that fails
// forever in the logs.
func (s *Server) registerPanel(ctx context.Context) error {
	if !s.Config.Panel.Enabled {
		return nil
	}
	s.Config.Panel = s.Config.Panel.WithDefaults()
	if !s.Config.Server.IsIAMMode() || s.auth == nil {
		return fmt.Errorf("panel.enabled requires server.auth_mode %q: the console is asked about people by their OIDC subject", config.AuthModeIAM)
	}
	manifest := s.panelManifest()
	for _, p := range manifestPaths(manifest) {
		if err := s.checkPanelPath(p); err != nil {
			return err
		}
	}

	apiURL := strings.TrimSpace(s.Config.Panel.APIURL)
	if apiURL == "" {
		apiURL = s.control.APIURL()
	}
	panel, err := control.NewPanel(apiURL, s.Config.Panel.APIKey, 0)
	if err != nil {
		return err
	}

	s.view = newViewerGate(panel.Viewer)
	s.view.onError = func(subject string, err error) {
		s.logger.Warn("could not ask the console whether the person may view this app",
			zap.String("subject", subject), zap.Error(err))
	}
	// At sign-in the answer is fetched fresh, not taken from the cache.
	s.auth.OnSignIn = func(ctx context.Context, session auth.Session) {
		s.view.refresh(ctx, session.Subject)
	}
	s.logger.Info("### Panel integration on ###",
		zap.String("app", s.Config.Panel.AppKey), zap.String("api", apiURL))

	go s.keepRegistered(ctx, panel, manifest)
	return nil
}

// panelManifest is what this app registers: its description and version,
// where its pages and health endpoints are, and how to open catalog resources
// here.
func (s *Server) panelManifest() control.PanelManifest {
	base := s.Config.Server.Base()
	cfg := s.Config.Panel.WithDefaults()

	nav := make([]control.PanelNavItem, 0, len(cfg.Nav))
	for _, n := range cfg.Nav {
		nav = append(nav, control.PanelNavItem{Label: n.Label, Path: n.Path})
	}
	if len(nav) == 0 {
		nav = append(nav, control.PanelNavItem{Label: "Buckets", Path: base + "/object-storage/s3-bucket/buckets"})
	}
	links := make([]control.PanelLink, 0, len(cfg.Links))
	for _, l := range cfg.Links {
		links = append(links, control.PanelLink{Resource: l.Resource, Path: l.Path})
	}
	if len(links) == 0 {
		// Bucket links go through the resolver (resolve.go), which takes the
		// console's name for a bucket, tenanted or not.
		links = append(links, control.PanelLink{
			Resource: config.DefaultPanelLinkResource,
			Path:     base + "/iam/buckets/{name}?region={region}",
		})
	}
	return control.PanelManifest{
		Description: cfg.Description,
		Version:     version.Get(),
		Nav:         nav,
		Links:       links,
		Health:      control.PanelHealth{Live: base + "/livez", Ready: base + "/readyz"},
	}
}

func manifestPaths(m control.PanelManifest) []string {
	paths := []string{m.Health.Live, m.Health.Ready}
	for _, n := range m.Nav {
		paths = append(paths, n.Path)
	}
	for _, l := range m.Links {
		paths = append(paths, l.Path)
	}
	return paths
}

// checkPanelPath applies the console's own rule to a manifest path: a relative
// path under this app's base path, with no scheme, host, ".." or "//".
func (s *Server) checkPanelPath(p string) error {
	base := s.Config.Server.Base()
	pathPart, _, _ := strings.Cut(p, "?")
	switch {
	case !strings.HasPrefix(p, "/") || strings.Contains(pathPart, "//") || strings.Contains(p, `\`):
		return fmt.Errorf("panel: manifest path %q must be a relative path starting with one \"/\"", p)
	case strings.Contains(pathPart, ".."):
		return fmt.Errorf("panel: manifest path %q must not contain \"..\"", p)
	case base != "" && pathPart != base && !strings.HasPrefix(pathPart, base+"/"):
		return fmt.Errorf("panel: manifest path %q is outside server.base_path %q", p, base)
	}
	return nil
}

// keepRegistered registers the manifest now, and again every RegisterInterval
// once it has succeeded, so the console sees a live registration. A failure is
// retried with backoff up to five minutes; it never stops the panel serving.
func (s *Server) keepRegistered(ctx context.Context, panel *control.Panel, manifest control.PanelManifest) {
	const firstRetry, maxRetry = 5 * time.Second, 5 * time.Minute
	retry := firstRetry
	for {
		wait := s.Config.Panel.RegisterInterval
		app, err := panel.Register(ctx, manifest)
		if err != nil {
			s.logger.Error("could not register with the console; retrying",
				zap.Duration("in", retry), zap.Error(err))
			wait, retry = retry, min(retry*2, maxRetry)
		} else {
			s.logger.Info("registered with the console",
				zap.String("app", app.Key), zap.String("state", app.State), zap.String("version", manifest.Version))
			retry = firstRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// renderPage answers a request for one of the SPA's pages. With the panel
// integration on, a signed-in person the console will not admit gets the
// "No access" page instead; a visitor who is not signed in gets the SPA, which
// offers the sign-in.
func (s *Server) renderPage(c echo.Context, index []byte) error {
	if s.view == nil {
		return serveIndex(c, index)
	}
	if s.auth != nil {
		if session, ok := s.auth.Load(c); ok {
			if verdict := s.view.check(c.Request().Context(), session.Subject); verdict != viewAllowed {
				return s.renderNoAccess(c, verdict, session.Subject)
			}
		}
	}
	return serveIndex(c, s.withPanelHeader(index))
}

// headerEventsScript records the console header's events from the first
// moment, before the app's own code has run, into window.__panelHeader. The
// header may draw before the app starts listening, and an event missed then
// would leave the app waiting out its fallback timer for nothing. A failure to
// load the bundle at all counts as "failed".
const headerEventsScript = `(function(){var s=window.__panelHeader={state:"pending"};` +
	`addEventListener("snappcloud-header:ready",function(){s.state="ready"},true);` +
	`addEventListener("snappcloud-header:failed",function(){if(s.state!=="ready")s.state="failed"},true);` +
	`addEventListener("error",function(e){var t=e.target;if(t&&t.hasAttribute&&t.hasAttribute("data-panel-header")&&s.state!=="ready")s.state="failed"},true)})();`

var bodyOpenTag = regexp.MustCompile(`(?i)<body[^>]*>`)

// withPanelHeader embeds the console's header in index.html:
// the header bundle in <head>, and its element first in <body>. The console's
// access window goes beside the bundle when it is configured. All carry the
// response's nonce placeholder, which serveIndex fills in like the build's own.
// A page without the tags it needs is returned unchanged.
func (s *Server) withPanelHeader(index []byte) []byte {
	head := bytes.Index(index, []byte("</head>"))
	body := bodyOpenTag.FindIndex(index)
	if head < 0 || body == nil || body[0] < head {
		return index
	}
	p := s.Config.Panel.WithDefaults()
	nonce := cspNoncePlaceholder
	scripts := `<script nonce="` + nonce + `">` + headerEventsScript + `</script>` +
		`<script src="` + html.EscapeString(p.HeaderScript) + `" nonce="` + nonce + `" data-panel-header defer></script>`
	if p.AccessScript != "" {
		scripts += `<script src="` + html.EscapeString(p.AccessScript) + `" nonce="` + nonce + `" data-panel-access defer></script>`
	}
	element := `<snappcloud-header app="` + html.EscapeString(p.AppKey) + `"></snappcloud-header>`

	out := make([]byte, 0, len(index)+len(scripts)+len(element))
	out = append(out, index[:head]...)
	out = append(out, scripts...)
	out = append(out, index[head:body[1]]...)
	out = append(out, element...)
	return append(out, index[body[1]:]...)
}

var noAccessPage = template.Must(template.New("no-access").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
{{if .HeaderScript}}<script src="{{.HeaderScript}}" nonce="{{.Nonce}}" defer></script>{{end}}
<style>
body{margin:0;font-family:system-ui,-apple-system,"Segoe UI",sans-serif;color:#1f2328;background:#f6f8fa}
main{max-width:34rem;margin:18vh auto 0;padding:0 1rem}
h1{font-size:1.5rem;font-weight:600;margin:0 0 .75rem}
p{line-height:1.5;margin:0 0 1rem;color:#59636e}
a{color:#0969da}
@media (prefers-color-scheme:dark){body{color:#e6edf3;background:#0d1117}p{color:#9198a1}a{color:#4493f8}}
</style>
</head>
<body>
{{if .HeaderScript}}<snappcloud-header app="{{.AppKey}}"></snappcloud-header>{{end}}
<main>
<h1>{{.Title}}</h1>
<p>{{.Message}}</p>
{{if .Reason}}<p>{{.Reason}}</p>{{end}}
{{if .AskWhom}}<p>{{.AskWhom}}{{if .IAMURL}} <a href="{{.IAMURL}}">Open IAM</a>{{end}}</p>{{end}}
<p><a href="{{.HomeURL}}">Back to all apps</a> &middot; <a href="{{.SignOutURL}}">Sign out</a></p>
</main>
</body>
</html>
`))

// renderNoAccess is the page a refused person sees. It is the panel's own
// minimal page rather than the SPA, so a refused person never loads the app;
// it keeps the console's header, so they can still reach the apps they may.
//
// It names the app's owner team and explains the console's reason when the
// console gave them (contract additions an older console may not send), and
// falls back to the generic wording otherwise.
func (s *Server) renderNoAccess(c echo.Context, verdict viewVerdict, subject string) error {
	p := s.Config.Panel.WithDefaults()
	data := struct {
		Title, Message, Reason, AskWhom, IAMURL, HomeURL, SignOutURL, HeaderScript, AppKey, Nonce string
	}{
		Title:        "No access",
		Message:      "You do not have access to this app. Ask its owners for access, or open another app.",
		HomeURL:      p.HomeURL,
		SignOutURL:   p.SignOutURL,
		HeaderScript: p.HeaderScript,
		AppKey:       p.AppKey,
		Nonce:        cspNonce(c),
	}
	if verdict == viewUnknown {
		data.Message = "Your access to this app cannot be checked right now. Try again in a few minutes."
	} else if answer, ok := s.view.lastAnswer(subject); ok {
		data.Message = "You do not have access to this app."
		if answer.Reason == control.ViewerNone {
			data.Reason = "You hold no grant on this app, and no grant on any of its buckets. " +
				"A grant on a bucket also gives you this app."
		}
		// Only a console that reports reasons also implies view from bucket
		// grants (the same contract addition), so only then is a bucket grant
		// worth asking for.
		orBucket := ""
		if answer.Reason != "" {
			orBucket = ", or ask the admins of a team that owns a bucket you need for a grant on it"
		}
		if answer.OwnerTeam != "" {
			data.AskWhom = "It is owned by the " + answer.OwnerTeam + " team: ask one of its admins for access" + orBucket + "."
		} else {
			data.AskWhom = "Ask its owners for access" + orBucket + "."
		}
		data.IAMURL = strings.TrimRight(strings.TrimSpace(s.Config.Server.IAMConsoleURL), "/")
	}
	var buf bytes.Buffer
	if err := noAccessPage.Execute(&buf, data); err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.HTMLBlob(http.StatusForbidden, buf.Bytes())
}
