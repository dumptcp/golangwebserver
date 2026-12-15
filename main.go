package main

import (
	"bytes"
	"cmp"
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
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/klauspost/compress/gzip"
	brotli "github.com/molecule-man/go-brrr"
	"github.com/valyala/fasthttp"
)

const (
	fiveMinutes = "public, max-age=300, stale-while-revalidate=60, stale-if-error=86400"
	oneMinute   = "public, max-age=60"
	everyVisit  = "no-cache, must-revalidate"
	never       = "no-store, no-cache, must-revalidate, max-age=0"
	oneHour     = "public, max-age=3600"
	oneYear     = "public, max-age=31536000, immutable"
)

type mode struct {
	name        string
	pages       string
	compression bool
}

var modes = []mode{
	{"cache-all", fiveMinutes, true},
	{"cache-1-minute", oneMinute, true},
	{"cache-assets-only", everyVisit, true},
	{"no-cache+compression", never, true},
	{"cache-all-no-compression", fiveMinutes, false},
	{"cache-1-minute-no-compression", oneMinute, false},
	{"cache-assets-only-no-compression", everyVisit, false},
	{"no-cache", never, false},
}

var (
	compression bool
	etags       bool
	pageCC      string
	assetCC     string
	immutableCC string
	vRedirectCC []byte
	vErrorCC    []byte
)

func setMode(name string) {
	var m mode
	names := make([]string, len(modes))
	for i, each := range modes {
		names[i] = each.name
		if each.name == name {
			m = each
		}
	}
	if m.name == "" {
		log.Fatalf("bad MODE %q: use one of %s", name, strings.Join(names, ", "))
	}
	compression = m.compression
	etags = m.pages != never
	hour, kept, errs, redir := oneHour, oneYear, "no-store", oneHour
	if m.pages == never {
		hour, kept, errs, redir = never, never, never, never
	}
	suffix := ""
	if compression {
		suffix = ", no-transform"
		if m.pages == never {
			errs += suffix
		}
	}
	pageCC = m.pages + suffix
	assetCC = hour + suffix
	immutableCC = kept + suffix
	vRedirectCC = []byte(redir + suffix)
	vErrorCC = []byte(errs)
}

var (
	siteRoot   = envStr("ROOT", "/root/www")
	listenAddr = ":" + envStr("PORT", "80")
)

const (
	brotliFast, brotliBest = 6, 11
	gzipFast, gzipBest     = 6, 9

	startupGCPercent = 25

	defaultMaxInMemory = 2 * 1024 * 1024

	tcpNotSentLowat      = 16 * 1024
	fallbackUsableMemory = 1 << 30

	readBufferSize  = 16 * 1024
	writeBufferSize = 4 * 1024
	bodyLimit       = 16 * 1024

	defaultKeepAlive = 120

	maxRequestsPerConn = 100_000

	readTimeout     = 10 * time.Second
	writeTimeout    = 30 * time.Second
	shutdownTimeout = 30 * time.Second

	contentSecurityPolicy = "default-src 'self'; " +
		"base-uri 'self'; " +
		"form-action 'self' https:; " +
		"frame-ancestors 'self'; " +
		"frame-src https:; " +
		"img-src 'self' https: data: blob:; " +
		"media-src 'self' https: data: blob:; " +
		"style-src 'self' 'unsafe-inline' https:; " +
		"script-src 'self' 'unsafe-inline' https:; " +
		"worker-src 'self' blob:; " +
		"font-src 'self' https: data:; " +
		"connect-src 'self' https:; " +
		"object-src 'none'"

	permissionsPolicy = "interest-cohort=(), browsing-topics=()"

	strictContentSecurityPolicy = "default-src 'self'; " +
		"script-src 'self'; " +
		"style-src 'self'; " +
		"img-src 'self' data:; " +
		"font-src 'self'; " +
		"connect-src 'self'; " +
		"media-src 'self'; " +
		"object-src 'none'; " +
		"base-uri 'none'; " +
		"form-action 'self'; " +
		"frame-ancestors 'none'"
)

var (
	hAcceptRanges    = []byte("Accept-Ranges")
	hAllow           = []byte("Allow")
	hCacheControl    = []byte("Cache-Control")
	hContentRange    = []byte("Content-Range")
	hETag            = []byte("ETag")
	hLastModified    = []byte("Last-Modified")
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
	vDeny            = []byte("SAMEORIGIN")
	vHSTS            = []byte("max-age=31536000")
	vCOOP            = []byte("same-origin-allow-popups")
	vCORP            = []byte("cross-origin")
	vPermissions     = []byte(permissionsPolicy)
	vBr              = []byte("br")
	vGzip            = []byte("gzip")
	vHTTP10          = []byte("HTTP/1.0")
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
	ctype, cc, immCC     []byte
	etag, etagBr, etagGz []byte
	lastModified         []byte
	body                 []byte
	path                 string
	modified             int64
	size                 int

	pick atomic.Pointer[pickTable]

	ranges bool
	best   atomic.Bool
}

var cspHeader []byte

var overloadResponse = []byte("HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nRetry-After: 1\r\nContent-Length: 0\r\n\r\n")

var (
	maxInMemory = defaultMaxInMemory
	cacheBudget uint64
	cacheUsed   atomic.Int64

	memFiles, diskFiles int
	memBytes, diskBytes uint64
)

var site atomic.Pointer[map[string]*file]

var (
	loads           atomic.Int64
	compressing     sync.Mutex
	normalGCPercent int
)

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
	signal.Ignore(syscall.SIGPIPE)
	reload := reloadSignals()

	modeName := envStr("MODE", "cache-all")
	setMode(modeName)
	applyCSP(os.Getenv("CSP"))
	maxInMemory = envInt("MAX_IN_MEMORY", defaultMaxInMemory)
	maxConnections := envInt("MAX_CONNECTIONS", 0)
	maxPerIP := envInt("MAX_CONNECTIONS_PER_IP", 0)
	keepAlive := max(envInt("KEEP_ALIVE", defaultKeepAlive), 1)

	usable := usableMemory()
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(int64(usable / 2))
	}
	cacheBudget = usable / 4
	if v := os.Getenv("CACHE_MEMORY"); v != "" {
		n, err := parseByteSize(v)
		if err != nil {
			log.Fatalf("bad CACHE_MEMORY: %v", err)
		}
		cacheBudget = n
	}
	perIP := "unlimited"
	if maxPerIP > 0 {
		perIP = strconv.Itoa(maxPerIP)
	}
	log.Printf("mode: %s, processors: %d, usable memory: %d bytes, memory limit: %d bytes, cache budget: %d bytes, max in-memory file: %d bytes, max connections: %d (0 = no limit), per address: %s, keep-alive: %d seconds, max requests per connection: %d", modeName, runtime.GOMAXPROCS(0), usable, debug.SetMemoryLimit(-1), cacheBudget, maxInMemory, maxConnections, perIP, keepAlive, maxRequestsPerConn)

	normalGCPercent = debug.SetGCPercent(startupGCPercent)

	var lc net.ListenConfig
	configureListener(&lc)
	ln, err := lc.Listen(context.Background(), "tcp", listenAddr)
	if err != nil {
		fatalListen(err)
	}
	if maxPerIP > 0 {
		ln = &ipLimitListener{Listener: ln, ctr: &ipCounter{limit: maxPerIP}}
	}
	log.Printf("listening on %s", listenAddr)

	site.Store(&map[string]*file{})
	if !refresh("loaded") {
		log.Fatalf("no files found under %s\nput your website there, or name another folder with ROOT=/path/to/site", siteRoot)
	}
	go func() {
		for range reload {
			if !refresh("reloaded") {
				log.Printf("reload: no files found under %s, so the site stays as it was", siteRoot)
			}
		}
	}()

	app := fiber.New(fiber.Config{
		ReadTimeout:                  readTimeout,
		WriteTimeout:                 writeTimeout,
		IdleTimeout:                  time.Duration(keepAlive) * time.Second,
		ReadBufferSize:               readBufferSize,
		WriteBufferSize:              writeBufferSize,
		BodyLimit:                    bodyLimit,
		DisablePreParseMultipartForm: true,
		ReduceMemoryUsage:            true,
		Concurrency:                  cmp.Or(maxConnections, math.MaxInt32),
		CaseSensitive:                true,
		StrictRouting:                true,
		ErrorHandler:                 onError,
	})
	configureServer(app)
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

	if err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
		log.Fatal(err)
	}
	<-done
}

func refresh(done string) bool {
	debug.SetGCPercent(startupGCPercent)
	files := load(siteRoot, *site.Load())
	if len(files) == 0 {
		if compressing.TryLock() {
			debug.SetGCPercent(normalGCPercent)
			compressing.Unlock()
		}
		return false
	}
	if files[""] == nil {
		log.Printf("warning: %s has no index.html, so the home page will be \"404 Not Found\"", siteRoot)
	}
	log.Printf("%s %d files from %s (%d in memory / %d bytes, %d served from disk / %d bytes)", done, memFiles+diskFiles, siteRoot, memFiles, memBytes, diskFiles, diskBytes)
	site.Store(&files)
	mine := loads.Add(1)
	go func() {
		debug.FreeOSMemory()
		compressing.Lock()
		defer compressing.Unlock()
		if compression && loads.Load() == mine {
			procs := runtime.GOMAXPROCS(0)
			workers := max(1, procs/2)
			runtime.GOMAXPROCS(procs + workers)
			recompress(files, workers, mine)
			if os.Getenv("GOMAXPROCS") == "" {
				runtime.SetDefaultGOMAXPROCS()
			} else {
				runtime.GOMAXPROCS(procs)
			}
		}
		if loads.Load() == mine {
			debug.SetGCPercent(normalGCPercent)
			runtime.GC()
			debug.FreeOSMemory()
		}
	}()
	return true
}

func fatalListen(err error) {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		log.Fatalf("cannot listen on %s: permission denied\nrun it with sudo, or allow it once with `sudo setcap cap_net_bind_service=+ep %s`,\nor pick a port above 1023, like PORT=8080", listenAddr, os.Args[0])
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
		if string(req.Protocol()) != "HTTP/1.0" {
			ctx.SetConnectionClose()
			plain(ctx, fiber.StatusHTTPVersionNotSupported, vErrorCC)
			return nil
		}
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
	files := *site.Load()
	f := files[key]
	if f == nil {
		if strings.EqualFold(key, "favicon.ico") && files["favicon.png"] != nil {
			redirect(ctx, "/favicon.png")
			return nil
		}
		if !strings.HasSuffix(p, "/") && files[key+"/"] != nil {
			redirect(ctx, p+"/")
			return nil
		}
		notFound(ctx, files["404.html"])
		return nil
	}

	v := &f.pick.Load()[acceptMask(req)]
	cc := cacheControl(f, ctx.URI().QueryString())
	tag := variantETag(f, v.enc)
	if etags && validatorsMatch(req, f, tag) {
		writeNotModified(h, f, tag, cc)
		return nil
	}

	if f.body == nil {
		return serveDisk(ctx, f, isGet, cc)
	}

	start, end, ok := byteRange(ctx, f, len(v.body), isGet)
	if !ok {
		return nil
	}
	body := v.body[start:end]

	if etags {
		h.SetCanonical(hETag, tag)
		h.SetCanonical(hLastModified, f.lastModified)
	}
	h.SetCanonical(hCacheControl, cc)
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

func byteRange(ctx *fasthttp.RequestCtx, f *file, size int, isGet bool) (start, end int, ok bool) {
	if !f.ranges {
		return 0, size, true
	}
	req, h := &ctx.Request.Header, &ctx.Response.Header
	h.SetCanonical(hAcceptRanges, vBytes)
	rng := req.Peek(fiber.HeaderRange)
	if len(rng) == 0 || !isGet {
		return 0, size, true
	}
	if ir := req.Peek(fiber.HeaderIfRange); len(ir) > 0 && !(etags && (bytes.Equal(ir, f.etag) || bytes.Equal(ir, f.lastModified))) {
		return 0, size, true
	}
	switch first, last, res := parseRange(rng, size); res {
	case rangeOK:
		h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes %d-%d/%d", first, last, size))
		h.SetStatusCode(fiber.StatusPartialContent)
		return first, last + 1, true
	case rangeUnsatisfiable:
		h.SetCanonical(hContentRange, fmt.Appendf(nil, "bytes */%d", size))
		h.SetStatusMessage(msgRangeNotSatis)
		plain(ctx, fiber.StatusRequestedRangeNotSatisfiable, vErrorCC)
		return 0, 0, false
	}
	return 0, size, true
}

func serveDisk(ctx *fasthttp.RequestCtx, f *file, isGet bool, cc []byte) error {
	h := &ctx.Response.Header
	start, end, ok := byteRange(ctx, f, f.size, isGet)
	if !ok {
		return nil
	}
	if etags {
		h.SetCanonical(hETag, f.etag)
		h.SetCanonical(hLastModified, f.lastModified)
	}
	h.SetCanonical(hCacheControl, cc)
	if compression {
		h.SetCanonical(hVary, vAcceptEncoding)
	}
	securityHeaders(h)
	h.SetContentTypeBytes(f.ctype)
	n := end - start
	if !isGet || n == 0 {
		h.SetContentLength(n)
		return nil
	}
	fh, err := os.Open(f.path)
	if err == nil && start > 0 {
		if _, err = fh.Seek(int64(start), io.SeekStart); err != nil {
			fh.Close()
		}
	}
	if err != nil {
		plain(ctx, fiber.StatusNotFound, vErrorCC)
		return nil
	}
	ctx.Response.SetBodyStream(fh, n)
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
		case len(coding) == 6 && bytes.EqualFold(coding, []byte("x-gzip")):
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
	if cspHeader != nil {
		h.SetCanonical(hCSP, cspHeader)
	}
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

func configureServer(app *fiber.App) {
	app.Server().MaxRequestsPerConn = maxRequestsPerConn
}

func variantETag(f *file, enc []byte) []byte {
	switch {
	case bytes.Equal(enc, vBr):
		return f.etagBr
	case bytes.Equal(enc, vGzip):
		return f.etagGz
	default:
		return f.etag
	}
}

func weakETag(strong []byte, suffix string) []byte {
	b := make([]byte, 0, len(strong)+len(suffix)+3)
	b = append(b, 'W', '/')
	b = append(b, strong[:len(strong)-1]...)
	b = append(b, '-')
	b = append(b, suffix...)
	b = append(b, '"')
	return b
}

func cacheControl(f *file, query []byte) []byte {
	if len(f.immCC) > 0 && wantsVersion(query, f.etag) {
		return f.immCC
	}
	return f.cc
}

func wantsVersion(query, etag []byte) bool {
	if len(etag) < 2 || etag[0] != '"' || etag[len(etag)-1] != '"' {
		return false
	}
	token := etag[1 : len(etag)-1]
	for len(query) > 0 {
		var part []byte
		part, query, _ = bytes.Cut(query, []byte{'&'})
		if rest, ok := bytes.CutPrefix(part, []byte("v=")); ok && bytes.Equal(rest, token) {
			return true
		}
	}
	return false
}

func fingerprinted(lower string) bool {
	name := lower
	if i := strings.LastIndexByte(lower, '/'); i >= 0 {
		name = lower[i+1:]
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return false
	}
	stem := name[:dot]
	at := strings.LastIndexAny(stem, ".-_")
	if at < 0 || at+1 >= len(stem) {
		return false
	}
	token := stem[at+1:]
	if len(token) < 8 || len(token) > 64 {
		return false
	}
	var digit, letter bool
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'f':
			letter = true
		default:
			return false
		}
	}
	return digit && letter
}

func etagCore(tag []byte) []byte {
	tag = bytes.TrimSpace(tag)
	return bytes.TrimPrefix(tag, []byte("W/"))
}

func etagMatches(list, etag []byte) bool {
	ours := etagCore(etag)
	for len(list) > 0 {
		var item []byte
		item, list, _ = bytes.Cut(list, []byte{','})
		item = etagCore(item)
		if bytes.Equal(item, []byte("*")) || bytes.Equal(item, ours) {
			return true
		}
	}
	return false
}

func notModifiedSince(ims []byte, modified int64) bool {
	t, err := http.ParseTime(string(bytes.TrimSpace(ims)))
	if err != nil {
		return false
	}
	return modified <= t.Unix()
}

func validatorsMatch(req *fasthttp.RequestHeader, f *file, etag []byte) bool {
	if inm := req.Peek(fiber.HeaderIfNoneMatch); len(inm) > 0 {
		return etagMatches(inm, etag)
	}
	if ims := req.Peek(fiber.HeaderIfModifiedSince); len(ims) > 0 {
		return notModifiedSince(ims, f.modified)
	}
	return false
}

func writeNotModified(h *fasthttp.ResponseHeader, f *file, etag, cc []byte) {
	h.SetStatusCode(fiber.StatusNotModified)
	h.SetCanonical(hETag, etag)
	h.SetCanonical(hLastModified, f.lastModified)
	h.SetCanonical(hCacheControl, cc)
	if compression {
		h.SetCanonical(hVary, vAcceptEncoding)
	}
}

func applyCSP(setting string) {
	cspHeader = parseCSP(setting)
	trimmed := strings.TrimSpace(setting)
	switch trimmed {
	case "", "strict", "off":
	default:
		if !headerSafe(trimmed) {
			log.Printf("CSP has characters a header cannot carry, so the built-in policy is used")
		}
	}
}

func parseCSP(setting string) []byte {
	switch strings.TrimSpace(setting) {
	case "":
		return []byte(contentSecurityPolicy)
	case "strict":
		return []byte(strictContentSecurityPolicy)
	case "off":
		return nil
	default:
		s := strings.TrimSpace(setting)
		if headerSafe(s) {
			return []byte(s)
		}
		return []byte(contentSecurityPolicy)
	}
}

func headerSafe(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

func httpDate(t time.Time) (text []byte, unix int64) {
	sec := t.UTC().Truncate(time.Second)
	return []byte(sec.Format(http.TimeFormat)), sec.Unix()
}

type ipCounter struct {
	limit int
	mu    sync.Mutex
	n     map[string]int
}

func (c *ipCounter) take(ip net.IP) bool {
	if c == nil || c.limit <= 0 || ip == nil || ip.IsLoopback() {
		return true
	}
	key := canonicalIP(ip).String()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key] >= c.limit {
		return false
	}
	if c.n == nil {
		c.n = make(map[string]int)
	}
	c.n[key]++
	return true
}

func (c *ipCounter) release(ip net.IP) {
	if c == nil || c.limit <= 0 || ip == nil || ip.IsLoopback() {
		return
	}
	key := canonicalIP(ip).String()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key] <= 1 {
		delete(c.n, key)
		return
	}
	c.n[key]--
}

type ipLimitListener struct {
	net.Listener
	ctr *ipCounter
}

func (l *ipLimitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := remoteIP(c)
		if l.ctr.take(ip) {
			if ip == nil || ip.IsLoopback() {
				return c, nil
			}
			return &trackedConn{Conn: c, ip: ip, ctr: l.ctr}, nil
		}
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = c.Write(overloadResponse)
		_ = c.Close()
	}
}

func canonicalIP(ip net.IP) net.IP {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4
	}
	return ip
}

func remoteIP(c net.Conn) net.IP {
	addr, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || addr == nil {
		return nil
	}
	return addr.IP
}

type trackedConn struct {
	net.Conn
	once sync.Once
	ip   net.IP
	ctr  *ipCounter
}

func (c *trackedConn) Close() error {
	c.once.Do(func() { c.ctr.release(c.ip) })
	return c.Conn.Close()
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

func notFound(ctx *fasthttp.RequestCtx, f *file) {
	if f == nil {
		plain(ctx, fiber.StatusNotFound, vErrorCC)
		return
	}
	if f.body == nil {
		_ = serveDisk(ctx, f, !ctx.IsHead(), vErrorCC)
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

type found struct {
	rel, path string
	size      int64
	mtime     time.Time
}

func load(root string, old map[string]*file) map[string]*file {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	files := map[string]*file{}
	memFiles, diskFiles, memBytes, diskBytes = 0, 0, 0, 0
	cacheUsed.Store(0)
	var all []found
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
		all = append(all, found{filepath.ToSlash(rel), path, info.Size(), info.ModTime()})
		return nil
	})
	slices.SortFunc(all, func(a, b found) int {
		return cmp.Or(cmp.Compare(a.size, b.size), cmp.Compare(a.rel, b.rel))
	})

	var total int64
	for _, f := range all {
		total += f.size
	}
	loaded := make([]*file, len(all))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), 1+int(total>>19)) {
		wg.Go(func() {
			var p packer
			for i := int(next.Add(1)) - 1; i < len(all); i = int(next.Add(1)) - 1 {
				loaded[i] = loadFile(all[i], &p, old[all[i].rel])
			}
		})
	}
	wg.Wait()

	for i, f := range loaded {
		switch {
		case f == nil:
			continue
		case f.body == nil:
			diskFiles++
			diskBytes += uint64(f.size)
		default:
			memFiles++
		}
		files[all[i].rel] = f
	}
	memBytes = uint64(cacheUsed.Load())
	for rel, f := range files {
		if rel == "index.html" {
			files[""] = f
		} else if dir, ok := strings.CutSuffix(rel, "/index.html"); ok {
			files[dir+"/"] = f
		}
	}
	return files
}

func reserve(n int) bool {
	for {
		used := cacheUsed.Load()
		if uint64(used)+uint64(n) > cacheBudget {
			return false
		}
		if cacheUsed.CompareAndSwap(used, used+int64(n)) {
			return true
		}
	}
}

func loadFile(f found, p *packer, old *file) *file {
	ctype, cc, imm := fileMeta(f.rel)
	sum := fnv.New64a()
	var body []byte
	if f.size <= int64(maxInMemory) && reserve(int(f.size)) {
		if b, err := os.ReadFile(f.path); err == nil && int64(len(b)) == f.size {
			body = b
			_, _ = sum.Write(body)
		} else {
			cacheUsed.Add(-f.size)
		}
	}
	if body == nil {
		fh, err := os.Open(f.path)
		if err != nil {
			return nil
		}
		var buf [32 << 10]byte
		_, err = io.CopyBuffer(sum, fh, buf[:])
		fh.Close()
		if err != nil {
			return nil
		}
	}
	etag := fmt.Appendf(nil, `"%016x"`, sum.Sum64())
	lm, modified := httpDate(f.mtime)
	if old != nil && bytes.Equal(old.etag, etag) && (old.body == nil) == (body == nil) {
		copies := 0
		for _, v := range old.pick.Load() {
			if v.enc != nil {
				copies += len(v.body)
			}
		}
		if reserve(copies) {
			return old
		}
	}
	out := &file{
		ctype: []byte(ctype), cc: cc, immCC: imm, etag: etag,
		etagBr: weakETag(etag, "br"), etagGz: weakETag(etag, "gz"),
		lastModified: lm, modified: modified,
		body: body, path: f.path, size: int(f.size), ranges: true,
	}
	var br, gz []byte
	if body != nil && compression && compressible(ctype) {
		br = fits(smaller(p.brotli(body), body))
		gz = fits(smaller(p.gzip(body), body))
		out.ranges = br == nil && gz == nil
	}
	out.pick.Store(newPickTable(body, br, gz))
	return out
}

func fits(compressed []byte) []byte {
	if compressed != nil && reserve(len(compressed)) {
		return compressed
	}
	return nil
}

func fileMeta(rel string) (ctype string, cc, imm []byte) {
	ext := strings.ToLower(filepath.Ext(rel))
	ctype = contentTypes[ext]
	if ctype == "" {
		ctype = mime.TypeByExtension(ext)
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	extra := ""
	if !compression && !compressible(ctype) {
		extra = ", no-transform"
	}
	if ext == ".html" || ext == ".htm" {
		return ctype, []byte(pageCC + extra), nil
	}
	if !etags {
		return ctype, []byte(assetCC + extra), nil
	}
	if fingerprinted(strings.ToLower(rel)) {
		return ctype, []byte(immutableCC + extra), nil
	}
	return ctype, []byte(assetCC + extra), []byte(immutableCC + extra)
}

func recompress(files map[string]*file, workers int, load int64) {
	start := time.Now()
	work := make(chan *file)
	var wg sync.WaitGroup
	var n atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := packer{best: true}
			for f := range work {
				cur := f.pick.Load()
				br := tighten(cur[acceptBr], func() []byte { return p.brotli(f.body) })
				gz := tighten(cur[acceptGzip], func() []byte { return p.gzip(f.body) })
				f.pick.Store(newPickTable(f.body, br, gz))
				f.best.Store(true)
				n.Add(1)
			}
		}()
	}
	seen := map[*file]bool{}
	for _, f := range files {
		if loads.Load() != load {
			break
		}
		if !f.ranges && !f.best.Load() && !seen[f] {
			seen[f] = true
			work <- f
		}
	}
	close(work)
	wg.Wait()
	log.Printf("recompressed %d files at the strongest levels in %s", n.Load(), time.Since(start).Round(time.Millisecond))
}

func smaller(compressed, than []byte) []byte {
	if len(compressed) > 0 && len(compressed) < len(than) {
		return bytes.Clone(compressed)
	}
	return nil
}

func tighten(old variant, compress func() []byte) []byte {
	if old.enc == nil {
		return nil
	}
	if next := smaller(compress(), old.body); next != nil {
		return next
	}
	return old.body
}

func newPickTable(body, br, gz []byte) *pickTable {
	t := pickTable{{body: body}, {body: body}, {body: body}}
	if br != nil {
		t[acceptBr] = variant{body: br, enc: vBr}
	}
	if gz != nil {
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

type packer struct {
	best bool
	out  bytes.Buffer
	br   *brotli.Writer
	gz   *gzip.Writer
}

func (p *packer) brotli(b []byte) []byte {
	if p.best {
		out, _ := brotli.Compress(b, brotliBest)
		return out
	}
	p.out.Reset()
	if p.br == nil {
		var err error
		if p.br, err = brotli.NewWriter(&p.out, brotliFast); err != nil {
			return nil
		}
	} else {
		p.br.Reset(&p.out)
	}
	return p.finish(p.br, b)
}

func (p *packer) gzip(b []byte) []byte {
	p.out.Reset()
	if p.gz == nil {
		level := gzipFast
		if p.best {
			level = gzipBest
		}
		var err error
		if p.gz, err = gzip.NewWriterLevel(&p.out, level); err != nil {
			return nil
		}
	} else {
		p.gz.Reset(&p.out)
	}
	return p.finish(p.gz, b)
}

func (p *packer) finish(w io.WriteCloser, b []byte) []byte {
	if _, err := w.Write(b); err != nil {
		return nil
	}
	if err := w.Close(); err != nil {
		return nil
	}
	return p.out.Bytes()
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

func physicalMemory() uint64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0
			}
			kb, _ := strconv.ParseUint(fields[0], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

func cgroupMemoryLimit() uint64 {
	b, _ := os.ReadFile("/proc/self/cgroup")
	var limit uint64
	for _, line := range strings.Split(string(b), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		root, file := "/sys/fs/cgroup", "memory.max"
		if parts[0] != "0" {
			if !slices.Contains(strings.Split(parts[1], ","), "memory") {
				continue
			}
			root, file = "/sys/fs/cgroup/memory", "memory.limit_in_bytes"
		}
		for dir := filepath.Join(root, parts[2]); strings.HasPrefix(dir, root); dir = filepath.Dir(dir) {
			b, _ := os.ReadFile(filepath.Join(dir, file))
			n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
			if err == nil && n > 0 && n < 1<<62 && (limit == 0 || n < limit) {
				limit = n
			}
			if dir == root {
				break
			}
		}
	}
	return limit
}

func envStr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseUint(v, 10, 31)
	if err != nil {
		log.Fatalf("bad %s: %v", key, err)
	}
	return int(n)
}

func parseByteSize(s string) (uint64, error) {
	digits := strings.TrimRight(s, "KMGTiBkmgtb ")
	n, err := strconv.ParseUint(strings.TrimSpace(digits), 10, 64)
	shift := 0
	if suffix := strings.TrimSpace(s[len(digits):]); suffix != "" {
		shift = 10 * strings.IndexByte("BKMGT", strings.ToUpper(suffix)[0])
	}
	if err != nil || shift < 0 || n > math.MaxUint64>>shift {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n << shift, nil
}
