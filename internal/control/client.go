// Package control talks to the S3-compatible authorization endpoint used in
// AuthModeIAM.
//
// It speaks only standard protocols — S3 for bucket metadata and policies, AWS
// STS for short-lived credentials — so any service implementing them can back
// the panel. Nothing here is specific to a particular authorization system.
//
// The split that matters: this endpoint answers WHICH buckets a user may touch
// and with WHAT permission, and vends the credential for object work. Object
// bytes never pass through it; they go straight to the gateway.
package control

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/snapp-incubator/S3-Panel/internal/metrics"
)

// Client is a bearer-authenticated client for the control endpoint.
type Client struct {
	baseURL string
	stsURL  string
	apiURL  string
	// clientKey identifies this panel to the control endpoint as a trusted front
	// end. Empty when the endpoint requires none.
	clientKey string
	http      *http.Client
}

// clientKeyHeader carries clientKey. It must match the control endpoint's
// STSClientHeader; the header keeps its historical name because it began as
// an STS-only gate, but IAM now demands it on /s3 too
// (awss3.require_client_key_on_s3).
const clientKeyHeader = "X-IAM-STS-Client"

// PanelHeader returns the header that marks a request as this panel's: the
// client key, or nil when none is configured. For callers that reach the
// control endpoint without a Client, such as the readiness probe.
func PanelHeader(key string) http.Header {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	h := http.Header{}
	h.Set(clientKeyHeader, key)
	return h
}

// WithClientKey sets the shared secret the control endpoint may require (the
// sts_client_key setting). It is sent on EVERY call — bucket list, stats and
// policy on the S3 surface as well as minting and sign-out on STS — so the
// endpoint can admit this panel and refuse a CLI on both.
//
// A setter rather than another constructor argument: the key is optional, the
// control endpoint works without it, and every existing caller and test should
// keep building a client the same way.
func (c *Client) WithClientKey(key string) *Client {
	c.clientKey = strings.TrimSpace(key)
	return c
}

// markPanel adds the client key to a request, when one is configured. The
// user's bearer token on the same request still says WHO is asking; this says
// the request came through a front end that authorizes every request, rather
// than from a CLI holding a credential.
func (c *Client) markPanel(req *http.Request) {
	if c.clientKey != "" {
		req.Header.Set(clientKeyHeader, c.clientKey)
	}
}

// New builds a client. stsURL may be empty, in which case it is derived from
// baseURL by replacing the last path segment with "sts".
func New(baseURL, stsURL string, timeout time.Duration) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("object_storage_config.control_url is required in iam auth mode")
	}
	if _, err := url.Parse(baseURL); err != nil {
		return nil, fmt.Errorf("invalid control_url: %w", err)
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	stsURL = strings.TrimRight(strings.TrimSpace(stsURL), "/")
	if stsURL == "" {
		stsURL = deriveSTSURL(baseURL)
	}

	return &Client{baseURL: baseURL, stsURL: stsURL, apiURL: deriveAPIURL(baseURL), http: &http.Client{Timeout: timeout, Transport: metrics.Transport("iam", nil)}}, nil
}

// deriveSTSURL swaps the last path segment for "sts", which is the layout the
// AWS surfaces conventionally use (…/s3 and …/sts side by side).
func deriveSTSURL(baseURL string) string {
	if idx := strings.LastIndex(baseURL, "/"); idx > len("https:/") {
		return baseURL[:idx] + "/sts"
	}
	return baseURL + "/sts"
}

// Bucket is one entry from ListBuckets.
//
// Name, CreationDate and BucketRegion are standard S3. The rest are optional
// elements a control endpoint may add; a plain S3 implementation simply leaves
// them empty and the panel degrades to showing no permission badges.
type Bucket struct {
	Name           string    `xml:"Name"`
	CreationDate   time.Time `xml:"CreationDate"`
	BucketRegion   string    `xml:"BucketRegion"`
	Tenant         string    `xml:"Tenant"`
	RealName       string    `xml:"RealName"`
	S3Name         string    `xml:"S3Name"`
	Permissions    []string  `xml:"Permissions>Permission"`
	GrantedViaTeam string    `xml:"GrantedViaTeam"`
	// ResourceID is the bucket's IAM resource ID ("<service>|bucket|<name>"),
	// which addresses its page in the IAM console. Empty from an endpoint that
	// does not report it.
	ResourceID string `xml:"ResourceID"`
}

// DisplayName is what a user should see: the bare bucket name when the endpoint
// reports one, otherwise whatever it called the bucket.
func (b Bucket) DisplayName() string {
	if b.RealName != "" {
		return b.RealName
	}
	return b.Name
}

// GatewayName is the name the S3 gateway knows this bucket by: the endpoint's
// own S3Name when it reports one, otherwise the name it listed.
//
// A control endpoint may legitimately omit S3Name — a plain S3 implementation
// leaves these extra elements empty — and the panel must still address the
// bucket by something the gateway recognises rather than skipping the rewrite.
func (b Bucket) GatewayName() string {
	if b.S3Name != "" {
		return b.S3Name
	}
	return b.Name
}

// permissionRead is the only permission implied by an endpoint that reports
// none. It matches the panel's own permRead.
const permissionRead = "read"

// Can reports whether the caller holds a permission on this bucket.
//
// An endpoint that reports no permissions at all is treated as READ-only, not as
// permissive. A stock S3 service still works — it has already decided access by
// answering the call, and browsing is all the panel asks of it — but an empty
// list can no longer authorize a mutation.
//
// The difference matters because in iam mode this is the only enforcement point:
// the minted credential is scoped to an owning ACCOUNT, not to a bucket, so
// nothing downstream re-checks. Treating empty as permissive meant a control
// endpoint that dropped <Permissions>, or renamed the element so the silent XML
// decode yielded an empty slice, handed owner — the sole gate on
// DELETE /bucket/delete — to everyone who could see the bucket.
func (b Bucket) Can(permission string) bool {
	if len(b.Permissions) == 0 {
		return strings.EqualFold(permission, permissionRead)
	}
	for _, p := range b.Permissions {
		if strings.EqualFold(p, permission) {
			return true
		}
	}
	return false
}

type listAllMyBucketsResult struct {
	XMLName xml.Name `xml:"ListAllMyBucketsResult"`
	Buckets []Bucket `xml:"Buckets>Bucket"`
	Owner   struct {
		ID          string `xml:"ID"`
		DisplayName string `xml:"DisplayName"`
	} `xml:"Owner"`
}

// BucketStats is a bucket's usage. Object count and size have no S3 verb, so
// they come from the control endpoint's own sub-resource.
type BucketStats struct {
	Name         string   `xml:"Name"`
	Tenant       string   `xml:"Tenant"`
	Region       string   `xml:"Region"`
	NumObjects   int64    `xml:"NumObjects"`
	SizeBytes    int64    `xml:"SizeBytes"`
	QuotaBytes   int64    `xml:"QuotaBytes"`
	QuotaObjects int64    `xml:"QuotaObjects"`
	Permissions  []string `xml:"Permissions>Permission"`
}

// Credentials is one short-lived credential set for object operations.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time
	Endpoint        string
	Region          string
	SessionID       string
	// ParentUser is the RGW account the credential belongs to — normally the team
	// account owning the bucket, not the signed-in person.
	ParentUser string
}

type getSessionTokenResponse struct {
	XMLName xml.Name `xml:"GetSessionTokenResponse"`
	Result  struct {
		Credentials struct {
			AccessKeyID     string    `xml:"AccessKeyId"`
			SecretAccessKey string    `xml:"SecretAccessKey"`
			SessionToken    string    `xml:"SessionToken"`
			Expiration      time.Time `xml:"Expiration"`
		} `xml:"Credentials"`
		Endpoint   string `xml:"Endpoint"`
		Region     string `xml:"Region"`
		SessionID  string `xml:"SessionId"`
		ParentUser string `xml:"ParentUser"`
	} `xml:"GetSessionTokenResult"`
}

// s3Error is the standard S3 error body, so a failure can be reported with the
// endpoint's own code and message rather than a bare status.
type s3Error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

// stsError is the STS (AWS query protocol) error body: the same fields, one
// level down, under an <ErrorResponse> root. The STS surface answers with it.
type stsError struct {
	XMLName xml.Name `xml:"ErrorResponse"`
	Error   struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

// parseControlError reads the endpoint's own code and message from either
// error shape, reporting false when the body is neither.
func parseControlError(payload []byte) (code, message string, ok bool) {
	var s3 s3Error
	if xml.Unmarshal(payload, &s3) == nil && s3.Code != "" {
		return s3.Code, s3.Message, true
	}
	var sts stsError
	if xml.Unmarshal(payload, &sts) == nil && sts.Error.Code != "" {
		return sts.Error.Code, sts.Error.Message, true
	}
	return "", "", false
}

// Error carries a control-endpoint failure, keeping the HTTP status so handlers
// can pass an authorization failure through as one instead of flattening it to
// a 500.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Message
}

// ListBuckets returns every bucket the caller may use.
//
// One call covers every region the endpoint knows about — that is the whole
// point of routing the listing through it rather than through a per-region
// gateway.
func (c *Client) ListBuckets(ctx context.Context, token string) ([]Bucket, error) {
	body, err := c.do(ctx, http.MethodGet, token, "/", nil, "")
	if err != nil {
		return nil, err
	}
	var out listAllMyBucketsResult
	if err := xml.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse bucket list: %w", err)
	}
	return out.Buckets, nil
}

// BucketStats fetches one bucket's usage.
func (c *Client) BucketStats(ctx context.Context, token, bucket, region string) (*BucketStats, error) {
	body, err := c.do(ctx, http.MethodGet, token, "/"+url.PathEscape(bucket)+"?stats", nil, region)
	if err != nil {
		return nil, err
	}
	var out BucketStats
	if err := xml.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse bucket stats: %w", err)
	}
	return &out, nil
}

// BucketPolicy returns a bucket's policy document, or (nil, nil) when it has
// none. A bucket with no policy is an ordinary state, not an error.
func (c *Client) BucketPolicy(ctx context.Context, token, bucket, region string) (json.RawMessage, error) {
	body, err := c.do(ctx, http.MethodGet, token, "/"+url.PathEscape(bucket)+"?policy", nil, region)
	if err != nil {
		var apiErr *Error
		if ok := asError(err, &apiErr); ok && apiErr.Code == "NoSuchBucketPolicy" {
			return nil, nil
		}
		return nil, err
	}
	// An empty 200 — or a 200 carrying XML, which some gateways answer ?policy
	// with — is "this bucket has no policy", the same ordinary state as
	// NoSuchBucketPolicy. Returned as a document it would be a non-nil,
	// zero-length RawMessage whose own MarshalJSON then fails ("unexpected end of
	// JSON input"), turning the whole bucket detail response into a 500.
	if !json.Valid(body) {
		return nil, nil
	}
	return json.RawMessage(body), nil
}

// SessionCredentials asks the STS surface for the short-lived credential object
// operations are signed with.
func (c *Client) SessionCredentials(ctx context.Context, token, region, tenant, bucket, access string, ttl time.Duration) (*Credentials, error) {
	form := url.Values{}
	form.Set("Action", "GetSessionToken")
	if ttl > 0 {
		form.Set("DurationSeconds", fmt.Sprintf("%d", int64(ttl.Seconds())))
	}
	if region != "" {
		form.Set("Region", region)
	}
	// One credential reaches one tenant's buckets. Naming the tenant is what lets
	// a caller who holds buckets in several of them work in all of them, a
	// credential at a time, instead of being confined to whichever tenant the
	// endpoint happened to choose.
	if tenant != "" {
		form.Set("Tenant", tenant)
	}
	// Naming the exact bucket is what lets the control endpoint mint under the
	// account that OWNS it. A tenant can hold several such accounts owning
	// different buckets, so the tenant alone can only ever identify one of them.
	if bucket != "" {
		form.Set("Bucket", bucket)
	}
	// The access level this request needs. The endpoint clamps it against the
	// caller's grants, so it can only ever narrow what would otherwise be issued
	// — asking for more than the grants allow yields the grants, not the ask.
	if access != "" {
		form.Set("Access", access)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.stsURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build STS request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.markPanel(req)

	body, err := c.send(req)
	if err != nil {
		return nil, err
	}

	var out getSessionTokenResponse
	if err := xml.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse STS response: %w", err)
	}
	return &Credentials{
		AccessKeyID:     out.Result.Credentials.AccessKeyID,
		SecretAccessKey: out.Result.Credentials.SecretAccessKey,
		SessionToken:    out.Result.Credentials.SessionToken,
		Expiration:      out.Result.Credentials.Expiration,
		Endpoint:        out.Result.Endpoint,
		Region:          out.Result.Region,
		SessionID:       out.Result.SessionID,
		ParentUser:      out.Result.ParentUser,
	}, nil
}

// do issues one request against the control endpoint.
func (c *Client) do(ctx context.Context, method, token, path string, body io.Reader, region string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("build control request: %w", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if region != "" {
		// Disambiguates a bucket name that exists in more than one region.
		req.Header.Set("region", region)
	}
	c.markPanel(req)
	return c.send(req)
}

func (c *Client) send(req *http.Request) ([]byte, error) {
	applyActAs(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call control endpoint: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // nothing actionable on close

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read control response: %w", err)
	}
	if resp.StatusCode >= 400 {
		apiErr := &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(payload))}
		if code, message, ok := parseControlError(payload); ok {
			apiErr.Code, apiErr.Message = code, message
		}
		return nil, apiErr
	}
	return payload, nil
}

// asError unwraps a *Error without pulling in errors.As at every call site.
func asError(err error, target **Error) bool {
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}

// RevokeSessions asks the control endpoint to drop the credentials it issued to
// one front end for the signed-in person.
//
// The subject is never sent: the endpoint uses the authenticated principal, so
// this cannot be pointed at anybody else. client is passed explicitly because
// the default there is "console" and the caller should be deliberate about it —
// sending "" would revoke a shell credential too.
func (c *Client) RevokeSessions(ctx context.Context, token, region, client string) error {
	u := c.stsURL + "/logout?client=" + url.QueryEscape(client)
	if region != "" {
		u += "&region=" + url.QueryEscape(region)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	applyActAs(req)
	c.markPanel(req)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close() //nolint:errcheck // response discarded
	if res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("revoke sessions: status %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// RevokeSession revokes ONE session credential the control endpoint issued
// (DELETE <sts>/sessions/{id}?region=). The endpoint revokes it only for the
// session's owner, which, for a credential minted while acting as a debug user,
// is that debug user: the context must carry the same act-as.
func (c *Client) RevokeSession(ctx context.Context, token, region, id string) error {
	u := c.stsURL + "/sessions/" + url.PathEscape(id) + "?region=" + url.QueryEscape(region)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	applyActAs(req)
	c.markPanel(req)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close() //nolint:errcheck // response discarded
	if res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("revoke session: status %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}
