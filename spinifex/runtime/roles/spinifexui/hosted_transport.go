package spinifexui

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	v4 "github.com/aws/aws-sdk-go/aws/signer/v4"
)

// hostedRequestHeaders are the modeled request headers the proxy passes on.
// Every other header, the browser credential and cookie included, stays here.
var hostedRequestHeaders = []string{
	"Accept", "Content-Type", "Content-Md5", "X-Amz-Target", "X-Amz-User-Agent", "Amz-Sdk-Invocation-Id",
	"Amz-Sdk-Request", "Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since",
	"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Expires",
}

// hostedSignatureHeaders are the browser SigV4 headers, which the server
// replaces with its own signature.
var hostedSignatureHeaders = map[string]bool{
	"X-Amz-Security-Token": true, "X-Amz-Date": true, "X-Amz-Content-Sha256": true,
}

// hostedPresignParams are the query parameters of a presigned request.
var hostedPresignParams = []string{
	"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-Security-Token",
	"X-Amz-Signature", "X-Amz-SignedHeaders",
}

// consoleHeaders are the browser policy headers the console sets. A service
// reply never replaces them.
var consoleHeaders = []string{
	"Clear-Site-Data", "Content-Security-Policy", "Content-Security-Policy-Report-Only",
	"Cross-Origin-Embedder-Policy", "Cross-Origin-Opener-Policy", "Cross-Origin-Resource-Policy",
	"Permissions-Policy", "Referrer-Policy", "Refresh", "Strict-Transport-Security",
	"X-Content-Type-Options", "X-Frame-Options",
}

// objectCacheControlHeader carries the stored Cache-Control of an object to
// the console for display only, as the reply itself is never cached.
const objectCacheControlHeader = "X-Spx-Object-Cache-Control"

// proxyContentPolicy makes a proxied reply inert when the browser opens it as
// a page: it runs in an opaque origin with no script or subresource.
const proxyContentPolicy = "sandbox; default-src 'none'"

// hopHeaders are the hop-by-hop headers of RFC 9110, which a proxy never
// passes on.
var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade",
}

// copyRequestHeaders copies the modeled headers and the x-amz-* service
// headers, except the browser signature.
func copyRequestHeaders(dst, src http.Header) {
	hop := connectionNamed(src)
	for k, v := range src {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if hop[ck] || hostedSignatureHeaders[ck] {
			continue
		}
		if strings.HasPrefix(ck, "X-Amz-") || slices.Contains(hostedRequestHeaders, ck) {
			dst[ck] = append([]string(nil), v...)
		}
	}
}

// copyResponseHeaders copies the service response headers, except the
// hop-by-hop headers, cookies, cross-origin grants and the console policy
// headers. It then adds the sandbox policy beside the console policy and keeps
// the reply out of caches, as the session cookie authorised it.
func copyResponseHeaders(dst, src http.Header) {
	hop := connectionNamed(src)
	for k, v := range src {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if hop[ck] || slices.Contains(hopHeaders, ck) || slices.Contains(consoleHeaders, ck) || ck == "Set-Cookie" ||
			strings.HasPrefix(ck, "Access-Control-") {
			continue
		}
		dst[ck] = append([]string(nil), v...)
	}
	dst.Add("Content-Security-Policy", proxyContentPolicy)
	dst.Set("X-Content-Type-Options", "nosniff")
	dst.Set("Cache-Control", "no-store")
	dst.Del("Expires")
}

// connectionNamed returns the headers that Connection names, which are
// hop-by-hop for this request only.
func connectionNamed(h http.Header) map[string]bool {
	out := map[string]bool{}
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out[textproto.CanonicalMIMEHeaderKey(name)] = true
			}
		}
	}
	return out
}

// framedBody reports an aws-chunked or trailer body, whose framing would
// carry the browser's chunk signatures to the service.
func framedBody(h http.Header) bool {
	for _, v := range h.Values("Content-Encoding") {
		if strings.Contains(strings.ToLower(v), "aws-chunked") {
			return true
		}
	}
	return h.Get("X-Amz-Decoded-Content-Length") != "" || h.Get("X-Amz-Trailer") != "" ||
		strings.HasPrefix(h.Get("X-Amz-Content-Sha256"), "STREAMING-")
}

// browserSigned reports a request that carries the browser's own SigV4
// credentials, which the console never replaces with the session role.
func browserSigned(r *http.Request) bool {
	_, auth := r.Header["Authorization"]
	_, token := r.Header["X-Amz-Security-Token"]
	return auth || token || presigned(r.URL.Query())
}

// presigned reports a query that carries a SigV4 presignature.
func presigned(q url.Values) bool {
	for _, p := range hostedPresignParams {
		if _, ok := q[p]; ok {
			return true
		}
	}
	return false
}

// upstreamURL is the service URL for the browser request: the same escaped
// path after the console prefix, and the same query.
func upstreamURL(r *http.Request, prefix, host string) (*url.URL, bool) {
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	if escaped == r.URL.EscapedPath() {
		return nil, false
	}
	if escaped == "" {
		escaped = "/"
	}
	u, err := url.Parse("https://" + host + escaped)
	if err != nil || u.Host != host {
		return nil, false
	}
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		return nil, false
	}
	u.RawQuery = r.URL.RawQuery
	return u, true
}

// roleSigner signs for the session role. s3 sends the path unescaped once
// more and the payload unsigned, so the body streams.
func roleSigner(s *hostedSession, s3 bool) *v4.Signer {
	creds := credentials.NewStaticCredentials(aws.StringValue(s.creds.AccessKeyId),
		aws.StringValue(s.creds.SecretAccessKey), aws.StringValue(s.creds.SessionToken))
	return v4.NewSigner(creds, func(v *v4.Signer) {
		if s3 {
			v.DisableURIPathEscaping = true
			v.UnsignedPayload = true
			v.DisableRequestBodyOverwrite = true
		}
	})
}

// sessionFor admits the session named by the cookie for one request. It
// writes the refusal itself.
func (b *hostedBroker) sessionFor(w http.ResponseWriter, r *http.Request, route string) (*hostedSession, bool) {
	sid := sessionCookie(r)
	if sid == "" {
		b.fail(w, r, route, http.StatusUnauthorized, "no session")
		return nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), hostedStoreBudget)
	defer cancel()
	s, err := b.state.admit(ctx, sid)
	switch {
	case err != nil:
		b.storeFail(w, r, route, err)
		return nil, false
	case s == nil:
		b.fail(w, r, route, http.StatusUnauthorized, "no session")
		return nil, false
	}
	return s, true
}

// proxy serves /proxy/awsgw/. A request with no session cookie keeps the
// access-key path. A hosted request names one operation in the fixed table;
// the server signs it for the session role.
func (b *hostedBroker) proxy(keyProxy http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const route = "proxy.awsgw"
		if _, err := r.Cookie(hostedSessionCookie); err != nil {
			keyProxy.ServeHTTP(w, r)
			return
		}
		if browserSigned(r) {
			b.fail(w, r, route, http.StatusBadRequest, "browser signature with a hosted session")
			return
		}
		if !b.sameOrigin(r) {
			b.fail(w, r, route, http.StatusForbidden, "not same-origin")
			return
		}
		u, ok := upstreamURL(r, "/proxy/awsgw", b.gateway)
		if !ok || framedBody(r.Header) || presigned(r.URL.Query()) {
			b.fail(w, r, route, http.StatusBadRequest, "request outside the hosted shape")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, hostedBodyLimit+1))
		if err != nil {
			b.fail(w, r, route, http.StatusBadRequest, "unreadable body")
			return
		}
		if len(body) > hostedBodyLimit {
			b.fail(w, r, route, http.StatusRequestEntityTooLarge, "body over the limit")
			return
		}
		out, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
		if err != nil {
			b.fail(w, r, route, http.StatusInternalServerError, "request build failed")
			return
		}
		copyRequestHeaders(out.Header, r.Header)
		// Classify what is sent, so a dropped header cannot change the operation.
		op, err := b.table.classify(out.Method, out.URL, out.Header, body)
		if err != nil {
			b.fail(w, r, route, http.StatusForbidden, err.Error())
			return
		}
		s, ok := b.sessionFor(w, r, route)
		if !ok {
			return
		}
		region := b.region
		if op.Region != "" {
			region = op.Region
		}
		if _, err := roleSigner(s, false).Sign(out, bytes.NewReader(body), op.Service, region, b.cfg.Now()); err != nil {
			b.fail(w, r, route, http.StatusInternalServerError, "signing failed")
			return
		}
		b.forward(w, r, route, op.Action, out, hostedStreamActions[op.Action])
	})
}

// forward sends the signed request and copies the reply. A stream reply is
// flushed as it arrives and ends when the browser leaves.
func (b *hostedBroker) forward(w http.ResponseWriter, r *http.Request, route, action string, out *http.Request, stream bool) {
	resp, err := b.transport.RoundTrip(out)
	if err != nil {
		b.fail(w, r, route, http.StatusBadGateway, "upstream unreachable")
		return
	}
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del(objectCacheControlHeader)
	if stored := resp.Header.Get("Cache-Control"); route == "proxy.s3" && action == "HeadObject" &&
		resp.StatusCode == http.StatusOK && stored != "" {
		w.Header().Set(objectCacheControlHeader, stored)
	}
	b.record(r, route, resp.StatusCode, false, action, "forwarded signed")
	w.WriteHeader(resp.StatusCode)
	if stream {
		copyFlushing(w, resp.Body)
		return
	}
	_, _ = io.Copy(w, resp.Body)
	// Only a foreground operation that the gateway accepted is user activity.
	if renewsIdle(action) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		b.touch(r, route)
	}
}

// touch refreshes the idle time after the reply is sent. A failure leaves
// the reply as it is.
func (b *hostedBroker) touch(r *http.Request, route string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), hostedStoreBudget)
	defer cancel()
	if err := b.state.touch(ctx, sessionCookie(r)); err != nil {
		slog.Warn("Hosted session idle refresh failed", "route", route, "outcome", storeOutcome(err))
	}
}

// s3Operation names the console S3 operation of a request by method, path
// depth and query keys, or returns "" for any other request.
func s3Operation(method string, depth int, q url.Values) string {
	has := func(k string) bool { _, ok := q[k]; return ok }
	only := func(keys ...string) bool {
		for k := range q {
			if k != "x-id" && !slices.Contains(keys, k) {
				return false
			}
		}
		return true
	}
	switch {
	case depth == 0 && method == http.MethodGet && only():
		return "ListBuckets"
	case depth == 1 && method == http.MethodPut && only():
		return "CreateBucket"
	case depth == 1 && method == http.MethodDelete && only():
		return "DeleteBucket"
	case depth == 1 && method == http.MethodGet && q.Get("list-type") == "2" &&
		only("list-type", "prefix", "delimiter", "continuation-token", "max-keys", "start-after", "encoding-type", "fetch-owner"):
		return "ListObjectsV2"
	case depth == 1 && method == http.MethodPost && has("delete") && only("delete"):
		return "DeleteObjects"
	case depth == 2 && method == http.MethodHead && only():
		return "HeadObject"
	case depth == 2 && method == http.MethodGet && only():
		return "GetObject"
	case depth == 2 && method == http.MethodPut && only():
		return "PutObject"
	case depth == 2 && method == http.MethodPut && has("partNumber") && has("uploadId") && only("partNumber", "uploadId"):
		return "UploadPart"
	case depth == 2 && method == http.MethodDelete && only():
		return "DeleteObject"
	case depth == 2 && method == http.MethodDelete && has("uploadId") && only("uploadId"):
		return "AbortMultipartUpload"
	case depth == 2 && method == http.MethodPost && has("uploads") && only("uploads"):
		return "CreateMultipartUpload"
	case depth == 2 && method == http.MethodPost && has("uploadId") && only("uploadId"):
		return "CompleteMultipartUpload"
	}
	return ""
}

// s3Proxy serves /proxy/s3/ for a hosted session. It signs the console S3
// operations with an unsigned payload and streams both bodies.
func (b *hostedBroker) s3Proxy(keyProxy http.Handler, store string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const route = "proxy.s3"
		if _, err := r.Cookie(hostedSessionCookie); err != nil {
			keyProxy.ServeHTTP(w, r)
			return
		}
		if browserSigned(r) {
			b.fail(w, r, route, http.StatusBadRequest, "browser signature with a hosted session")
			return
		}
		if !b.sameOrigin(r) {
			b.fail(w, r, route, http.StatusForbidden, "not same-origin")
			return
		}
		u, ok := upstreamURL(r, "/proxy/s3", store)
		if !ok || framedBody(r.Header) || presigned(r.URL.Query()) {
			b.fail(w, r, route, http.StatusBadRequest, "request outside the hosted shape")
			return
		}
		depth := 0
		if p := strings.Trim(u.Path, "/"); p != "" {
			depth = min(strings.Count(p, "/")+1, 2)
		}
		q := r.URL.Query()
		op := s3Operation(r.Method, depth, q)
		switch op {
		case "":
			b.fail(w, r, route, http.StatusForbidden, "operation outside the table")
			return
		case "ListObjectsV2":
			if slices.ContainsFunc(q["delimiter"], func(v string) bool { return v != "" }) {
				b.fail(w, r, route, http.StatusForbidden, "delimiter listing waits for a bounded backend")
				return
			}
		case "ListBuckets":
			b.fail(w, r, route, http.StatusForbidden, "bucket listing waits for a bounded backend")
			return
		case "CreateMultipartUpload", "UploadPart", "CompleteMultipartUpload", "AbortMultipartUpload":
			b.fail(w, r, route, http.StatusForbidden, "multipart upload waits for a bounded backend")
			return
		}
		var body io.Reader
		if r.ContentLength > 0 {
			body = r.Body
		} else if r.ContentLength < 0 {
			b.fail(w, r, route, http.StatusLengthRequired, "body without a length")
			return
		}
		out, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), body)
		if err != nil {
			b.fail(w, r, route, http.StatusInternalServerError, "request build failed")
			return
		}
		out.ContentLength = r.ContentLength
		copyRequestHeaders(out.Header, r.Header)
		// A copy source turns an upload into a copy of stored bytes.
		for k := range out.Header {
			if strings.HasPrefix(k, "X-Amz-Copy-Source") {
				b.fail(w, r, route, http.StatusForbidden, "copy source outside the table")
				return
			}
		}
		s, ok := b.sessionFor(w, r, route)
		if !ok {
			return
		}
		if _, err := roleSigner(s, true).Sign(out, nil, "s3", b.region, b.cfg.Now()); err != nil {
			b.fail(w, r, route, http.StatusInternalServerError, "signing failed")
			return
		}
		b.forward(w, r, route, op, out, false)
	})
}
