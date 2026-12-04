package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/andybalholm/brotli"
	"github.com/gofiber/fiber/v3"
	"github.com/klauspost/compress/gzip"
	"github.com/valyala/fasthttp"
)

const compression = true

const etags = false

const htmlCacheControl = "no-store, no-cache, must-revalidate, max-age=0, no-transform"
const assetCacheControl = "no-store, no-cache, must-revalidate, max-age=0, no-transform"

const noTransformOnlyForPrecompressedTypes = false

const redirectCacheControl = "no-store, no-cache, must-revalidate, max-age=0, no-transform"
const errorCacheControl = "no-store, no-cache, must-revalidate, max-age=0, no-transform"

var (
	siteRoot   = envStr("ROOT", "/root/www")
	listenAddr = net.JoinHostPort(envStr("HOST", ""), envStr("PORT", "80"))
)

const (
	brotliFast, brotliBest           = 6, 11
	brotliMinWindow, brotliMaxWindow = 16, 22
	gzipFast, gzipBest               = 6, 9

	startupGCPercent = 25

	defaultMaxInMemory = 2 * 1024 * 1024

	tcpNotSentLowat      = 16 * 1024
	fallbackUsableMemory = 1 << 30

	readBufferSize  = 16 * 1024
	writeBufferSize = 4 * 1024
	bodyLimit       = 16 * 1024

	defaultKeepAlive = 120

	readTimeout     = 10 * time.Second
	writeTimeout    = 30 * time.Second
	shutdownTimeout = 30 * time.Second

	contentSecurityPolicy = "default-src 'self'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"frame-ancestors 'none'; " +
		"img-src 'self' data: blob:; " +
		"media-src 'self' data: blob:; " +
		"style-src 'self' 'unsafe-inline'; " +
		"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; " +
		"worker-src 'self' blob:; " +
		"font-src 'self'; " +
		"connect-src 'self'; " +
		"object-src 'none'; " +
		"upgrade-insecure-requests; " +
		"require-trusted-types-for 'script'; trusted-types 'none'"

	permissionsPolicy = "accelerometer=(), autoplay=(), camera=(), " +
		"display-capture=(), encrypted-media=(), fullscreen=(self), " +
		"geolocation=(), gyroscope=(), magnetometer=(), microphone=(), " +
		"midi=(), payment=(), picture-in-picture=(self), publickey-credentials-get=(), " +
		"screen-wake-lock=(), sync-xhr=(), usb=(), xr-spatial-tracking=()"
)

var (
	hAcceptRanges    = []byte("Accept-Ranges")
	hAllow           = []byte("Allow")
	hCacheControl    = []byte("Cache-Control")
	hContentRange    = []byte("Content-Range")
	hETag            = []byte("ETag")
	hLocation        = []byte("Location")
	hVary            = []byte("Vary")
	hNosniff         = []byte("X-Content-Type-Options")
	hReferrer        = []byte("Referrer-Policy")
	hFrame           = []byte("X-Frame-Options")
	hHSTS            = []byte("Strict-Transport-Security")
	hCSP             = []byte("Content-Security-Policy")
	hCOOP            = []byte("Cross-Origin-Opener-Policy")
	hCORP            = []byte("Cross-Origin-Resource-Policy")
	hPermissions     = []byte("Permissions-Policy")
	vBytes           = []byte("bytes")
	vAcceptEncoding  = []byte("Accept-Encoding")
	vGetHead         = []byte("GET, HEAD")
	vNosniff         = []byte("nosniff")
	vReferrer        = []byte("strict-origin-when-cross-origin")
	vDeny            = []byte("DENY")
	vHSTS            = []byte("max-age=31536000; includeSubDomains; preload")
	vCSP             = []byte(contentSecurityPolicy)
	vCOOP            = []byte("same-origin")
	vCORP            = []byte("same-origin")
	vPermissions     = []byte(permissionsPolicy)
	vBr              = []byte("br")
	vGzip            = []byte("gzip")
	vHTTP10          = []byte("HTTP/1.0")
	vRedirectCC      = []byte(redirectCacheControl)
	vErrorCC         = []byte(errorCacheControl)
	vTextPlain       = []byte("text/plain; charset=utf-8")
	msgRangeNotSatis = []byte("Range Not Satisfiable")
)

type variant struct {
	body []byte
	enc  []byte
}

type pickTable [3]variant

const (
	acceptIdentity = 0
	acceptBr       = 1
	acceptGzip     = 2
)

type file struct {
	ctype, cc, etag []byte
	body            []byte
	path            string
	size            int

	pick atomic.Pointer[pickTable]

	ranges bool
}

var (
	maxInMemory    = defaultMaxInMemory
	maxConnections = 0
	cacheBudget    uint64
	cachedRAM      uint64
	cacheMu        sync.Mutex
)

var overloadResponse = []byte("HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nRetry-After: 1\r\nContent-Length: 0\r\n\r\n")

const overloadDrain = 20 * time.Millisecond

type fileStream struct {
	r io.Reader
	c io.Closer
}

func (f fileStream) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f fileStream) Close() error               { return f.c.Close() }

var files = map[string]*file{}

var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".htm":         "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".json":        "application/json; charset=utf-8",
	".webmanifest": "application/json; charset=utf-8",
	".map":         "application/json; charset=utf-8",
	".svg":         "image/svg+xml; charset=utf-8",
	".txt":         "text/plain; charset=utf-8",
	".xml":         "application/xml; charset=utf-8",
	".csv":         "text/csv; charset=utf-8",
	".md":          "text/markdown; charset=utf-8",
	".vtt":         "text/vtt; charset=utf-8",
	".yaml":        "text/x-yaml; charset=utf-8",
	".yml":         "text/x-yaml; charset=utf-8",
	".toml":        "text/x-toml; charset=utf-8",
	".ini":         "text/plain; charset=utf-8",
	".conf":        "text/plain; charset=utf-8",
	".cfg":         "text/plain; charset=utf-8",
	".log":         "text/plain; charset=utf-8",
	".xslt":        "text/xml; charset=utf-8",
	".dtd":         "text/xml; charset=utf-8",
	".vcf":         "text/x-vcard; charset=utf-8",
	".wasm":        "application/wasm",
	".pdf":         "application/pdf",
	".zip":         "application/zip",
	".tgz":         "application/x-compressed",
	".rar":         "application/x-rar-compressed",

	".ico":  "image/x-icon",
	".png":  "image/png",
	".apng": "image/apng",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".jxl":  "image/jxl",
	".heic": "image/heic",

	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".eot":   "application/vnd.ms-fontobject",

	".mp4":  "video/mp4",
	".m4v":  "video/x-m4v",
	".mov":  "video/quicktime",
	".avi":  "video/x-msvideo",
	".webm": "video/webm",
	".ogv":  "video/ogg",
	".3gp":  "video/3gpp",
	".ts":   "video/mp2t",
	".m3u8": "application/vnd.apple.mpegurl",
	".mpd":  "application/dash+xml",

	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/ogg",
	".wav":  "audio/wav",
	".flac": "audio/flac",
	".weba": "audio/webm",
	".mid":  "audio/mid",
	".midi": "audio/mid",
	".aif":  "audio/aiff",
	".aiff": "audio/aiff",
}

func main() {
	ignoreSIGPIPE()

	maxInMemory = int(envUint("MAX_IN_MEMORY", defaultMaxInMemory))
	usable := usableMemory()
	raiseOpenFileLimit()
	maxConnections = connectionCap()

	keepAlive := envUint("KEEP_ALIVE", defaultKeepAlive)
	if keepAlive < 1 {
		log.Fatalf("bad KEEP_ALIVE: must be at least 1")
	}
	if keepAlive > uint64(math.MaxInt64/int64(time.Second)) {
		log.Fatalf("bad KEEP_ALIVE: %d", keepAlive)
	}
	idleTimeout := time.Duration(keepAlive) * time.Second

	memLimit := applyMemoryLimit(usable)
	cacheBudget = envBytes("CACHE_MEMORY", usable/4)
	log.Printf("usable memory: %d bytes, max connections: %s, memory limit: %d bytes, cache budget: %d bytes, keep-alive: %d seconds", usable, connectionCapLabel(maxConnections), memLimit, cacheBudget, keepAlive)

	normalGCPercent := debug.SetGCPercent(startupGCPercent)

	ln, err := listen(listenAddr)
	if err != nil {
		fatalListen(err)
	}
	log.Printf("listening on %s", listenAddr)

	load(siteRoot)
	if len(files) == 0 {
		log.Fatalf("no files found under %s", siteRoot)
	}
	mem, disk, memBytes, diskBytes := countLoaded()
	log.Printf("loaded %d files from %s (%d in memory / %d bytes, %d served from disk / %d bytes), cache budget %d bytes", mem+disk, siteRoot, mem, memBytes, disk, diskBytes, cacheBudget)
	log.Printf("max in-memory file: %d bytes, max connections: %s", maxInMemory, connectionCapLabel(maxConnections))
	go func() {
		if compression {
			if procs := runtime.GOMAXPROCS(0); procs < 2 {
				runtime.GOMAXPROCS(2)
				defer runtime.GOMAXPROCS(procs)
			}
			recompress()
		}
		debug.SetGCPercent(normalGCPercent)
		debug.FreeOSMemory()
	}()

	app := fiber.New(fiber.Config{
		ReadTimeout:                  readTimeout,
		WriteTimeout:                 writeTimeout,
		IdleTimeout:                  idleTimeout,
		ReadBufferSize:               readBufferSize,
		WriteBufferSize:              writeBufferSize,
		BodyLimit:                    bodyLimit,
		DisablePreParseMultipartForm: true,
		ReduceMemoryUsage:            true,
		Concurrency:                  math.MaxInt32,
		CaseSensitive:                true,
		StrictRouting:                true,
		ErrorHandler:                 onError,
	})
	app.All("/*", serve)

	done := make(chan struct{})
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
		<-stop
		log.Printf("shutting down: finishing in-flight requests (up to %s)", shutdownTimeout)
		_ = app.ShutdownWithTimeout(shutdownTimeout)
		close(done)
	}()

	served := net.Listener(ln)
	var gate *connGate
	if maxConnections > 0 {
		gate = &connGate{max: int64(maxConnections)}
		served = &capListener{Listener: ln, gate: gate}
	}
	if err := app.Listener(served, fiber.ListenConfig{
		DisableStartupMessage: true,
		BeforeServeFunc: func(app *fiber.App) error {
			if gate == nil {
				return nil
			}
			prev := app.Server().ConnState
			app.Server().ConnState = func(c net.Conn, state fasthttp.ConnState) {
				if state == fasthttp.StateClosed || state == fasthttp.StateHijacked {
					gate.release()
				}
				if prev != nil {
					prev(c, state)
				}
			}
			return nil
		},
	}); err != nil {
		log.Fatal(err)
	}
	<-done
}

type connGate struct {
	open atomic.Int64
	max  int64
}

func (g *connGate) acquire() bool {
	for {
		cur := g.open.Load()
		if cur >= g.max {
			return false
		}
		if g.open.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (g *connGate) release() {
	g.open.Add(-1)
}

type capListener struct {
	net.Listener
	gate *connGate
}

func (l *capListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.gate.acquire() {
			return c, nil
		}
		go rejectOverload(c)
	}
}

func rejectOverload(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(overloadDrain))
	var buf [4096]byte
	for {
		if _, err := c.Read(buf[:]); err != nil {
			break
		}
	}
	_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = c.Write(overloadResponse)
}

func fatalListen(err error) {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		log.Fatalf("cannot listen on %s: permission denied. Run as root, run `sudo setcap cap_net_bind_service=+ep %s`, or set PORT=8080 behind a reverse proxy.", listenAddr, os.Args[0])
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		log.Fatalf("cannot listen on %s: the port is in use", listenAddr)
	}
	log.Fatal(err)
}

func serve(c fiber.Ctx) error {
	ctx := c.RequestCtx()
	req, h := &ctx.Request.Header, &ctx.Response.Header
	if !req.IsHTTP11() {
		h.SetProtocol(vHTTP10)
	}
	isGet := req.IsGet()
	if !isGet && !req.IsHead() {
		h.SetCanonical(hAllow, vGetHead)
		plain(ctx, fiber.StatusMethodNotAllowed, vErrorCC)
		return nil
	}

	raw := ctx.URI().PathOriginal()
	p := decodePath(unsafe.String(unsafe.SliceData(raw), len(raw)))

	if strings.HasSuffix(p, "/index.html") {
		redirect(ctx, p[:len(p)-len("index.html")])
		return nil
	}

	key := strings.TrimPrefix(p, "/")
	f := files[key]
	if f == nil {
		if key == "favicon.ico" && files["favicon.png"] != nil {
			redirect(ctx, "/favicon.png")
			return nil
		}
		if !strings.HasSuffix(p, "/") && files[key+"/"] != nil {
			redirect(ctx, p+"/")
			return nil
		}
		notFound(ctx)
		return nil
	}

	if etags {
		if inm := req.Peek(fiber.HeaderIfNoneMatch); len(inm) > 0 && bytes.Contains(inm, f.etag) {
			h.SetStatusCode(fiber.StatusNotModified)
			h.SetCanonical(hETag, f.etag)
			h.SetCanonical(hCacheControl, f.cc)
			if compression && f.body != nil {
				h.SetCanonical(hVary, vAcceptEncoding)
			}
			return nil
		}
	}

	if f.body == nil {
		return serveDisk(ctx, f, isGet)
	}

	v := &f.pick.Load()[acceptMask(req)]
	body := v.body

	if f.ranges {
		h.SetCanonical(hAcceptRanges, vBytes)
		if rng := req.Peek(fiber.HeaderRange); len(rng) > 0 && isGet {
			if ir := req.Peek(fiber.HeaderIfRange); len(ir) == 0 || (etags && bytes.Equal(ir, f.etag)) {
				switch start, end, res := parseRange(rng, len(body)); res {
				case rangeOK:
					h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes %d-%d/%d", start, end, len(body)))
					h.SetStatusCode(fiber.StatusPartialContent)
					body = body[start : end+1]
				case rangeUnsatisfiable:
					h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes */%d", len(body)))
					h.SetStatusMessage(msgRangeNotSatis)
					plain(ctx, fiber.StatusRequestedRangeNotSatisfiable, vErrorCC)
					return nil
				}
			}
		}
	}

	if etags {
		h.SetCanonical(hETag, f.etag)
	}
	h.SetCanonical(hCacheControl, f.cc)
	if compression {
		h.SetCanonical(hVary, vAcceptEncoding)
	}
	securityHeaders(h)
	h.SetContentTypeBytes(f.ctype)
	if v.enc != nil {
		h.SetContentEncodingBytes(v.enc)
	}
	setBody(ctx, body)
	return nil
}

func serveDisk(ctx *fasthttp.RequestCtx, f *file, isGet bool) error {
	req, h := &ctx.Request.Header, &ctx.Response.Header
	start, end := 0, 0
	if f.size > 0 {
		end = f.size - 1
	}
	code := fiber.StatusOK
	if f.ranges {
		h.SetCanonical(hAcceptRanges, vBytes)
		if rng := req.Peek(fiber.HeaderRange); len(rng) > 0 && isGet {
			if ir := req.Peek(fiber.HeaderIfRange); len(ir) == 0 || (etags && bytes.Equal(ir, f.etag)) {
				switch s, e, res := parseRange(rng, f.size); res {
				case rangeOK:
					h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes %d-%d/%d", s, e, f.size))
					h.SetStatusCode(fiber.StatusPartialContent)
					start, end, code = s, e, fiber.StatusPartialContent
				case rangeUnsatisfiable:
					h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes */%d", f.size))
					h.SetStatusMessage(msgRangeNotSatis)
					plain(ctx, fiber.StatusRequestedRangeNotSatisfiable, vErrorCC)
					return nil
				}
			}
		}
	}
	if code == fiber.StatusOK {
		h.SetStatusCode(code)
	}
	if etags {
		h.SetCanonical(hETag, f.etag)
	}
	h.SetCanonical(hCacheControl, f.cc)
	securityHeaders(h)
	h.SetContentTypeBytes(f.ctype)
	n := 0
	if f.size > 0 {
		n = end - start + 1
	}
	if !isGet || n == 0 {
		h.SetContentLength(n)
		return nil
	}
	fh, err := os.Open(f.path)
	if err != nil {
		plain(ctx, fiber.StatusNotFound, vErrorCC)
		return nil
	}
	ctx.Response.SetBodyStream(fileStream{r: io.NewSectionReader(fh, int64(start), int64(n)), c: fh}, n)
	return nil
}

func acceptMask(req *fasthttp.RequestHeader) int {
	if !compression {
		return acceptIdentity
	}
	ae := req.Peek(fiber.HeaderAcceptEncoding)
	if string(ae) == "gzip, br" || string(ae) == "br, gzip" {
		return acceptBr
	}
	for _, b := range ae {
		if (b < ' ' && b != '\t') || b > '~' {
			return acceptIdentity
		}
	}
	var br, gz, any int8
	for len(ae) > 0 {
		var item []byte
		item, ae, _ = bytes.Cut(ae, []byte{','})
		coding, params, _ := bytes.Cut(item, []byte{';'})
		coding = bytes.TrimSpace(coding)
		var slot *int8
		switch {
		case len(coding) == 2 && coding[0]|0x20 == 'b' && coding[1]|0x20 == 'r':
			slot = &br
		case len(coding) == 4 && coding[0]|0x20 == 'g' && coding[1]|0x20 == 'z' && coding[2]|0x20 == 'i' && coding[3]|0x20 == 'p':
			slot = &gz
		case len(coding) == 1 && coding[0] == '*':
			slot = &any
		default:
			continue
		}
		*slot = 1
		for len(params) > 0 {
			var p []byte
			p, params, _ = bytes.Cut(params, []byte{';'})
			p = bytes.TrimSpace(p)
			if len(p) >= 2 && p[0]|0x20 == 'q' && p[1] == '=' {
				if q, err := strconv.ParseFloat(string(bytes.TrimSpace(p[2:])), 32); err == nil && q <= 0 {
					*slot = -1
				}
			}
		}
	}
	if br == 1 || (br == 0 && any == 1) {
		return acceptBr
	}
	if gz == 1 || (gz == 0 && any == 1) {
		return acceptGzip
	}
	return acceptIdentity
}

func securityHeaders(h *fasthttp.ResponseHeader) {
	h.SetCanonical(hNosniff, vNosniff)
	h.SetCanonical(hReferrer, vReferrer)
	h.SetCanonical(hFrame, vDeny)
	h.SetCanonical(hHSTS, vHSTS)
	h.SetCanonical(hCOOP, vCOOP)
	h.SetCanonical(hCORP, vCORP)
	h.SetCanonical(hCSP, vCSP)
	h.SetCanonical(hPermissions, vPermissions)
}

func plain(ctx *fasthttp.RequestCtx, code int, cc []byte) {
	h := &ctx.Response.Header
	h.SetStatusCode(code)
	if cc != nil {
		h.SetCanonical(hCacheControl, cc)
	}
	h.SetContentTypeBytes(vTextPlain)
	if msg := h.StatusMessage(); len(msg) > 0 {
		ctx.Response.SetBody(msg)
	} else {
		ctx.Response.SetBodyString(fasthttp.StatusMessage(code))
	}
}

func setBody(ctx *fasthttp.RequestCtx, body []byte) {
	ctx.Response.SetBodyRaw(body)
	if len(body) == 0 {
		ctx.Response.Header.SetContentLength(0)
	}
}

func onError(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	var fe *fiber.Error
	if errors.As(err, &fe) {
		code = fe.Code
	}
	ctx := c.RequestCtx()
	ctx.Response.Reset()
	if code == fiber.StatusNotImplemented {
		plain(ctx, code, nil)
		return nil
	}
	ctx.Response.Header.SetStatusCode(code)
	ctx.Response.Header.SetNoDefaultContentType(true)
	return nil
}

func notFound(ctx *fasthttp.RequestCtx) {
	f := files["404.html"]
	if f == nil {
		plain(ctx, fiber.StatusNotFound, vErrorCC)
		return
	}
	if f.body == nil {
		_ = serveDisk(ctx, f, !ctx.IsHead())
		ctx.Response.Header.SetStatusCode(fiber.StatusNotFound)
		ctx.Response.Header.SetCanonical(hCacheControl, vErrorCC)
		return
	}
	v := &f.pick.Load()[acceptMask(&ctx.Request.Header)]
	h := &ctx.Response.Header
	h.SetStatusCode(fiber.StatusNotFound)
	h.SetCanonical(hCacheControl, vErrorCC)
	if compression {
		h.SetCanonical(hVary, vAcceptEncoding)
	}
	securityHeaders(h)
	h.SetContentTypeBytes(f.ctype)
	if v.enc != nil {
		h.SetContentEncodingBytes(v.enc)
	}
	setBody(ctx, v.body)
}

func redirect(ctx *fasthttp.RequestCtx, dir string) {
	loc := redirectTarget(dir)
	if q := ctx.URI().QueryString(); len(q) > 0 && visibleASCII(q) {
		loc = append(append(loc, '?'), q...)
	}
	ctx.Response.Header.SetCanonical(hLocation, loc)
	plain(ctx, fiber.StatusMovedPermanently, vRedirectCC)
}

func visibleASCII(b []byte) bool {
	for _, c := range b {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

func redirectTarget(dir string) []byte {
	const hex = "0123456789ABCDEF"
	out := make([]byte, 0, len(dir)+8)
	out = append(out, '/')
	dir = strings.TrimLeft(dir, "/")
	for i := 0; i < len(dir); i++ {
		c := dir[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("/-_.~$&+,:;=@", c) >= 0 {
			out = append(out, c)
		} else {
			out = append(out, '%', hex[c>>4], hex[c&15])
		}
	}
	return out
}

func decodePath(p string) string {
	if strings.IndexByte(p, '%') < 0 {
		return p
	}
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+2 < len(p) && unhex(p[i+1]) >= 0 && unhex(p[i+2]) >= 0 {
			out = append(out, byte(unhex(p[i+1])<<4|unhex(p[i+2])))
			i += 2
			continue
		}
		out = append(out, p[i])
	}
	return strings.ToValidUTF8(string(out), "�")
}

func unhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'f':
		return int(c - 'a' + 10)
	case 'A' <= c && c <= 'F':
		return int(c - 'A' + 10)
	}
	return -1
}

const (
	rangeIgnore = iota
	rangeOK
	rangeUnsatisfiable
)

func parseRange(header []byte, size int) (start, end, result int) {
	const unit = "bytes="
	if size == 0 || len(header) < len(unit) || !strings.EqualFold(string(header[:len(unit)]), unit) {
		return 0, 0, rangeIgnore
	}
	spec := strings.TrimSpace(string(header[len(unit):]))
	if strings.Contains(spec, ",") {
		return 0, 0, rangeIgnore
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, rangeIgnore
	}
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)

	if first == "" {
		n, ok := parsePos(last)
		if !ok {
			return 0, 0, rangeIgnore
		}
		if n == 0 {
			return 0, 0, rangeUnsatisfiable
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, rangeOK
	}

	start, ok = parsePos(first)
	if !ok {
		return 0, 0, rangeIgnore
	}
	end = size - 1
	if last != "" {
		e, ok := parsePos(last)
		if !ok || e < start {
			return 0, 0, rangeIgnore
		}
		if e < end {
			end = e
		}
	}
	if start >= size {
		return 0, 0, rangeUnsatisfiable
	}
	return start, end, rangeOK
}

func parsePos(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		d := s[i]
		if d < '0' || d > '9' {
			return 0, false
		}
		if n > (math.MaxInt-9)/10 {
			n = math.MaxInt
		} else {
			n = n*10 + int(d-'0')
		}
	}
	return n, true
}

func load(root string) {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if path != root && strings.HasPrefix(d.Name(), ".") {
			if d.Name() == ".well-known" && d.IsDir() {
				return nil
			}
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if info.Size() > int64(maxInMemory) || uint64(info.Size()) > cacheRemaining() {
			hash, size, err := hashFile(path)
			if err != nil {
				return nil
			}
			addDisk(rel, path, size, hash)
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		add(rel, path, body)
		return nil
	})
	for rel, f := range files {
		if rel == "index.html" {
			files[""] = f
		} else if dir, ok := strings.CutSuffix(rel, "/index.html"); ok {
			files[dir+"/"] = f
		}
	}
}

func countFiles() int {
	n := 0
	for rel := range files {
		if rel != "" && !strings.HasSuffix(rel, "/") {
			n++
		}
	}
	return n
}

func countLoaded() (mem, disk int, memBytes, diskBytes uint64) {
	seen := map[*file]bool{}
	for rel, f := range files {
		if rel == "" || strings.HasSuffix(rel, "/") || seen[f] {
			continue
		}
		seen[f] = true
		if f.body == nil {
			disk++
			if f.size > 0 {
				diskBytes += uint64(f.size)
			}
			continue
		}
		mem++
		memBytes += uint64(len(f.body))
		if p := f.pick.Load(); p != nil {
			if p[acceptBr].enc != nil {
				memBytes += uint64(len(p[acceptBr].body))
			}
			if p[acceptGzip].enc != nil {
				memBytes += uint64(len(p[acceptGzip].body))
			}
		}
	}
	return mem, disk, memBytes, diskBytes
}

func hashFile(path string) (uint64, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	h := fnv.New64a()
	buf := make([]byte, 64*1024)
	n := 0
	for {
		c, err := f.Read(buf)
		if c > 0 {
			_, _ = h.Write(buf[:c])
			n += c
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, err
		}
	}
	return h.Sum64(), n, nil
}

func add(rel, path string, body []byte) {
	ext := strings.ToLower(filepath.Ext(rel))
	ctype := contentTypes[ext]
	if ctype == "" {
		ctype = mime.TypeByExtension(ext)
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}

	cc := assetCacheControl
	if ext == ".html" || ext == ".htm" {
		cc = htmlCacheControl
	}
	if noTransformOnlyForPrecompressedTypes && !compressible(ctype) {
		cc += ", no-transform"
	}

	h := fnv.New64a()
	_, _ = h.Write(body)
	sum := h.Sum64()

	var br, gz []byte
	if compression && compressible(ctype) {
		br = smaller(brotliOf(body, brotliFast, brotliMaxWindow), body)
		gz = smaller(gzipOf(body, gzipFast), body)
	}
	cost := uint64(len(body))
	if br != nil {
		cost += uint64(len(br))
	}
	if gz != nil {
		cost += uint64(len(gz))
	}
	if !reserveCache(cost) {
		addDisk(rel, path, len(body), sum)
		return
	}

	f := &file{ctype: []byte(ctype), cc: []byte(cc), etag: []byte(fmt.Sprintf(`"%016x"`, sum)), body: body}
	f.pick.Store(newPickTable(body, br, gz))
	f.ranges = br == nil && gz == nil
	f.size = len(body)
	files[rel] = f
}

func addDisk(rel, path string, size int, hash uint64) {
	ext := strings.ToLower(filepath.Ext(rel))
	ctype := contentTypes[ext]
	if ctype == "" {
		ctype = mime.TypeByExtension(ext)
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}

	cc := assetCacheControl
	if ext == ".html" || ext == ".htm" {
		cc = htmlCacheControl
	}
	if noTransformOnlyForPrecompressedTypes && !compressible(ctype) {
		cc += ", no-transform"
	}

	etag := fmt.Sprintf(`"%016x"`, hash)
	f := &file{ctype: []byte(ctype), cc: []byte(cc), etag: []byte(etag), path: path, size: size, ranges: true}
	f.pick.Store(newPickTable(nil, nil, nil))
	files[rel] = f
}

func recompress() {
	workers := max(1, runtime.GOMAXPROCS(0)/2)
	start := time.Now()
	work := make(chan *file)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				cur := f.pick.Load()
				br := tighten(brotliOf(f.body, brotliBest, brotliWindow(len(f.body))), cur[acceptBr], f.body)
				gz := tighten(gzipOf(f.body, gzipBest), cur[acceptGzip], f.body)
				oldExtra := variantExtra(cur[acceptBr], f.body) + variantExtra(cur[acceptGzip], f.body)
				newExtra := compressedExtra(br, f.body) + compressedExtra(gz, f.body)
				if newExtra > oldExtra {
					if !reserveCache(uint64(newExtra - oldExtra)) {
						continue
					}
				} else if oldExtra > newExtra {
					releaseCache(uint64(oldExtra - newExtra))
				}
				f.pick.Store(newPickTable(f.body, br, gz))
			}
		}()
	}
	n := 0
	seen := map[*file]bool{}
	for _, f := range files {
		if !f.ranges && !seen[f] {
			seen[f] = true
			work <- f
			n++
		}
	}
	close(work)
	wg.Wait()
	log.Printf("recompressed %d files at the strongest levels in %s", n, time.Since(start).Round(time.Millisecond))
}

func smaller(compressed, than []byte) []byte {
	if len(compressed) > 0 && len(compressed) < len(than) {
		return bytes.Clone(compressed)
	}
	return nil
}

func tighten(compressed []byte, old variant, raw []byte) []byte {
	than := raw
	if old.enc != nil {
		than = old.body
	}
	next := smaller(compressed, than)
	if next == nil && old.enc != nil {
		return old.body
	}
	return next
}

func variantExtra(v variant, raw []byte) int {
	if v.enc != nil && len(v.body) < len(raw) {
		return len(v.body)
	}
	return 0
}

func compressedExtra(b, raw []byte) int {
	if b != nil && len(b) < len(raw) {
		return len(b)
	}
	return 0
}

func newPickTable(body, br, gz []byte) *pickTable {
	t := pickTable{{body: body}, {body: body}, {body: body}}
	if br != nil && len(br) < len(body) {
		t[acceptBr] = variant{body: br, enc: vBr}
	}
	if gz != nil && len(gz) < len(body) {
		t[acceptGzip] = variant{body: gz, enc: vGzip}
	}
	return &t
}

func compressible(ctype string) bool {
	return strings.HasPrefix(ctype, "text/") ||
		strings.Contains(ctype, "javascript") ||
		strings.Contains(ctype, "json") ||
		strings.Contains(ctype, "svg") ||
		strings.Contains(ctype, "xml") ||
		strings.Contains(ctype, "x-icon") ||
		strings.Contains(ctype, "font/ttf") ||
		strings.Contains(ctype, "font/otf") ||
		strings.Contains(ctype, "application/wasm")
}

func brotliOf(b []byte, quality, lgwin int) []byte {
	buf := bytes.NewBuffer(make([]byte, 0, len(b)/2))
	w := brotli.NewWriterOptions(buf, brotli.WriterOptions{Quality: quality, LGWin: lgwin})
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func gzipOf(b []byte, level int) []byte {
	buf := bytes.NewBuffer(make([]byte, 0, len(b)/2))
	w, err := gzip.NewWriterLevel(buf, level)
	if err != nil {
		return nil
	}
	_, _ = w.Write(b)
	if err := w.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
}

func brotliWindow(size int) int {
	lgwin := brotliMinWindow
	for lgwin < brotliMaxWindow && 1<<lgwin-16 < size {
		lgwin++
	}
	return lgwin
}

func usableMemory() uint64 {
	total := physicalMemory()
	limit := cgroupMemoryLimit()
	switch {
	case total == 0 && limit == 0:
		return fallbackUsableMemory
	case total == 0:
		return limit
	case limit == 0 || limit > total:
		return total
	default:
		return limit
	}
}

func cacheRemaining() uint64 {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if cachedRAM >= cacheBudget {
		return 0
	}
	return cacheBudget - cachedRAM
}

func reserveCache(n uint64) bool {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if n > cacheBudget || cachedRAM > cacheBudget-n {
		return false
	}
	cachedRAM += n
	return true
}

func releaseCache(n uint64) {
	if n == 0 {
		return
	}
	cacheMu.Lock()
	if n > cachedRAM {
		cachedRAM = 0
	} else {
		cachedRAM -= n
	}
	cacheMu.Unlock()
}

func connectionCap() int {
	v := os.Getenv("MAX_CONNECTIONS")
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		log.Fatalf("bad MAX_CONNECTIONS: %v", err)
	}
	if n == 0 {
		return 0
	}
	if n > uint64(math.MaxInt) {
		log.Fatalf("bad MAX_CONNECTIONS: %d", n)
	}
	return int(n)
}

func connectionCapLabel(n int) string {
	if n <= 0 {
		return "unlimited"
	}
	return strconv.Itoa(n)
}

func applyMemoryLimit(usable uint64) int64 {
	prev := debug.SetMemoryLimit(-1)
	if os.Getenv("GOMEMLIMIT") != "" {
		return prev
	}
	limit := usable / 2
	if limit == 0 {
		limit = 1
	}
	if limit > uint64(math.MaxInt64) {
		limit = uint64(math.MaxInt64)
	}
	debug.SetMemoryLimit(int64(limit))
	return int64(limit)
}

func listen(addr string) (net.Listener, error) {
	var lc net.ListenConfig
	configureListener(&lc)
	return lc.Listen(context.Background(), "tcp", addr)
}

func envStr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envUint(key string, fallback int) uint64 {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			log.Fatalf("bad %s: %v", key, err)
		}
		return n
	}
	return uint64(fallback)
}

func envBytes(key string, fallback uint64) uint64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := parseByteSize(v)
	if err != nil {
		log.Fatalf("bad %s: %v", key, err)
	}
	return n
}

func parseByteSize(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	n, err := strconv.ParseUint(s[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	suffix := strings.TrimSpace(s[i:])
	if suffix == "" {
		return n, nil
	}
	var mult uint64
	switch strings.ToUpper(suffix) {
	case "K", "KB", "KI", "KIB":
		mult = 1 << 10
	case "M", "MB", "MI", "MIB":
		mult = 1 << 20
	case "G", "GB", "GI", "GIB":
		mult = 1 << 30
	case "T", "TB", "TI", "TIB":
		mult = 1 << 40
	default:
		return 0, fmt.Errorf("invalid size %q", s)
	}
	if n > math.MaxUint64/mult {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}
