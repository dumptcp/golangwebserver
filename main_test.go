package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/klauspost/compress/gzip"
	brotli "github.com/molecule-man/go-brrr"
	"github.com/valyala/fasthttp"
)

func loadSite(t *testing.T, budget uint64, site map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range site {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setMode("cache-all")
	maxInMemory, cacheBudget = 4096, budget
	files = load(root, nil)
	return root
}

var files map[string]*file

func TestTextIsKeptWithSmallerCompressedCopies(t *testing.T) {
	page := strings.Repeat("<p>the same line again and again</p>\n", 100)
	loadSite(t, 1<<20, map[string]string{"index.html": page, "about/index.html": "<p>about</p>", ".env": "SECRET=1"})

	home := files[""]
	if home == nil || home != files["index.html"] || files["about/"] != files["about/index.html"] {
		t.Fatalf("folders do not open their index.html: %v", files)
	}
	if files[".env"] != nil {
		t.Fatal("a dotfile was loaded")
	}
	table := home.pick.Load()
	if string(table[acceptIdentity].body) != page || home.ranges {
		t.Fatal("the page is not kept as it is")
	}
	br, err := brotli.Decompress(table[acceptBr].body)
	if err != nil || string(br) != page || string(table[acceptBr].enc) != "br" {
		t.Fatalf("brotli copy: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(table[acceptGzip].body))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := io.ReadAll(zr)
	if err != nil || string(gz) != page || string(table[acceptGzip].enc) != "gzip" {
		t.Fatalf("gzip copy: %v", err)
	}
	copies := len(table[acceptBr].body) + len(table[acceptGzip].body)
	if copies >= len(page) || memBytes != uint64(len(page)+len("<p>about</p>")+copies) {
		t.Fatalf("cache holds %d bytes for a %d byte page with %d bytes of copies", memBytes, len(page), copies)
	}
}

func TestAFullCacheKeepsTheSmallFiles(t *testing.T) {
	loadSite(t, 2000, map[string]string{"small.bin": strings.Repeat("a", 1000), "large.bin": strings.Repeat("b", 3000)})
	if files["small.bin"].body == nil || files["large.bin"].body != nil {
		t.Fatal("the small file should be in memory and the large one on disk")
	}
	if memFiles != 1 || memBytes != 1000 || diskFiles != 1 || diskBytes != 3000 {
		t.Fatalf("counted %d files / %d bytes in memory, %d / %d on disk", memFiles, memBytes, diskFiles, diskBytes)
	}

	loadSite(t, 500, map[string]string{"small.bin": strings.Repeat("a", 1000), "large.bin": strings.Repeat("b", 3000)})
	if files["small.bin"].body != nil || files["large.bin"].body != nil || memFiles != 0 || memBytes != 0 {
		t.Fatalf("a cache of 500 bytes holds %d files / %d bytes", memFiles, memBytes)
	}
}

func TestAFileOnDiskGetsANewETagWhenItChanges(t *testing.T) {
	site := map[string]string{"video.mp4": strings.Repeat("v", 8000)}
	root := loadSite(t, 1<<20, site)
	first := files["video.mp4"]
	if first.body != nil || !first.ranges || first.size != 8000 {
		t.Fatal("a file over MAX_IN_MEMORY should be served from disk")
	}
	files = load(root, nil)
	if !bytes.Equal(first.etag, files["video.mp4"].etag) {
		t.Fatal("the ETag changed though the file did not")
	}
	if err := os.WriteFile(filepath.Join(root, "video.mp4"), []byte(strings.Repeat("v", 8001)), 0o644); err != nil {
		t.Fatal(err)
	}
	files = load(root, nil)
	if bytes.Equal(first.etag, files["video.mp4"].etag) {
		t.Fatal("the ETag stayed the same though the file changed")
	}
}

func TestALargeFileOnDiskGetsANewETagWhenOnlyItsBytesChange(t *testing.T) {
	const size = 2<<20 + 1
	root := t.TempDir()
	path := filepath.Join(root, "video.mp4")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", size)), 0o644); err != nil {
		t.Fatal(err)
	}
	setMode("cache-all")
	maxInMemory, cacheBudget = defaultMaxInMemory, 1<<30
	files = load(root, nil)
	first := files["video.mp4"]
	if first == nil || first.body != nil || first.size != size {
		t.Fatal("a file over 2 MB should be served from disk")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime()
	if err := os.WriteFile(path, []byte(strings.Repeat("b", size)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(size) || !info.ModTime().Equal(mtime) {
		t.Fatalf("replacement size %d mtime %s, want size %d mtime %s", info.Size(), info.ModTime(), int64(size), mtime)
	}
	files = load(root, files)
	if files["video.mp4"] == nil || bytes.Equal(first.etag, files["video.mp4"].etag) {
		t.Fatal("the ETag stayed the same though the bytes changed")
	}
}

func TestAReloadKeepsWhatDidNotChange(t *testing.T) {
	page := strings.Repeat("<p>the same line again and again</p>\n", 100)
	root := loadSite(t, 1<<20, map[string]string{
		"index.html": page, "old.html": page, "gone.html": page, "video.mp4": strings.Repeat("v", 8000),
	})
	first := files
	recompress(first, 1, loads.Load())
	if !first["index.html"].best.Load() {
		t.Fatal("the strongest copies were not made")
	}

	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("old.html", "<p>new words</p>")
	write("new.html", "<p>hello</p>")
	if err := os.Remove(filepath.Join(root, "gone.html")); err != nil {
		t.Fatal(err)
	}
	second := load(root, first)

	if second["index.html"] != first["index.html"] || second[""] != second["index.html"] || second["video.mp4"] != first["video.mp4"] {
		t.Fatal("unchanged files were loaded again")
	}
	if second["old.html"] == first["old.html"] || string(second["old.html"].body) != "<p>new words</p>" || second["old.html"].best.Load() {
		t.Fatal("the changed page was not loaded again")
	}
	if second["new.html"] == nil || second["gone.html"] != nil {
		t.Fatal("added and removed pages were not noticed")
	}
	kept := second["index.html"].pick.Load()
	want := len(page) + len(kept[acceptBr].body) + len(kept[acceptGzip].body) + len("<p>new words</p>") + len("<p>hello</p>")
	if memBytes != uint64(want) || memFiles != 3 || diskFiles != 1 {
		t.Fatalf("counted %d bytes in %d files in memory and %d on disk, want %d bytes in 3 and 1", memBytes, memFiles, diskFiles, want)
	}
}

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		header     string
		start, end int
		result     int
	}{
		{"bytes=0-99", 0, 99, rangeOK},
		{"bytes=900-", 900, 999, rangeOK},
		{"bytes=-10", 990, 999, rangeOK},
		{"bytes=-5000", 0, 999, rangeOK},
		{"bytes=100-999999", 100, 999, rangeOK},
		{"BYTES=0-0", 0, 0, rangeOK},
		{"bytes=1000-", 0, 0, rangeUnsatisfiable},
		{"bytes=-0", 0, 0, rangeUnsatisfiable},
		{"bytes=0-9,20-29", 0, 0, rangeIgnore},
		{"bytes=9-0", 0, 0, rangeIgnore},
		{"bytes=a-b", 0, 0, rangeIgnore},
		{"lines=0-9", 0, 0, rangeIgnore},
		{"bytes=", 0, 0, rangeIgnore},
	} {
		start, end, result := parseRange([]byte(c.header), 1000)
		if result != c.result || (result == rangeOK && (start != c.start || end != c.end)) {
			t.Errorf("%q: got %d-%d result %d, want %d-%d result %d", c.header, start, end, result, c.start, c.end, c.result)
		}
	}
	if _, _, result := parseRange([]byte("bytes=0-0"), 0); result != rangeIgnore {
		t.Error("a range of an empty file should be ignored")
	}
}

func TestAcceptEncodingPrefersBrotliThenGzip(t *testing.T) {
	setMode("cache-all")
	for header, want := range map[string]int{
		"":                    acceptIdentity,
		"identity":            acceptIdentity,
		"deflate":             acceptIdentity,
		"gzip":                acceptGzip,
		"GZIP":                acceptGzip,
		"x-gzip":              acceptGzip,
		"br":                  acceptBr,
		"gzip, br":            acceptBr,
		"br, gzip":            acceptBr,
		"gzip, deflate, br":   acceptBr,
		"gzip;q=1.0, br;q=.1": acceptBr,
		"br;q=0, gzip":        acceptGzip,
		"gzip;q=0, br;q=0":    acceptIdentity,
		"*":                   acceptBr,
		"br;q=0, *":           acceptGzip,
		"br;q=0, gzip;q=0, *": acceptIdentity,
		"gzip\x01, br":        acceptIdentity,
	} {
		var h fasthttp.RequestHeader
		h.Set("Accept-Encoding", header)
		if got := acceptMask(&h); got != want {
			t.Errorf("%q: got %d, want %d", header, got, want)
		}
	}
	setMode("no-cache")
	var h fasthttp.RequestHeader
	h.Set("Accept-Encoding", "br")
	if acceptMask(&h) != acceptIdentity {
		t.Error("a version without compression must not pick a compressed copy")
	}
}

func TestPathsAndRedirects(t *testing.T) {
	for in, want := range map[string]string{
		"/about/":      "/about/",
		"/a%20b/c.htm": "/a b/c.htm",
		"/%61bout":     "/about",
		"/caf%C3%A9/":  "/café/",
		"/100%":        "/100%",
		"/%zz":         "/%zz",
		"/%ff":         "/�",
	} {
		if got := decodePath(in); got != want {
			t.Errorf("decodePath(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"/about/":  "/about/",
		"//evil/":  "/evil/",
		"/a b/":    "/a%20b/",
		"/café/":   "/caf%C3%A9/",
		"/x?y#z/":  "/x%3Fy%23z/",
		"/a\r\nb/": "/a%0D%0Ab/",
	} {
		if got := string(redirectTarget(in)); got != want {
			t.Errorf("redirectTarget(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]uint64{"1048576": 1 << 20, "512M": 512 << 20, "2G": 2 << 30, "2GiB": 2 << 30, "64 kb": 64 << 10, "1T": 1 << 40} {
		if got, err := parseByteSize(in); err != nil || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "lots", "12X", "99999999999999999999G"} {
		if _, err := parseByteSize(in); err == nil {
			t.Errorf("parseByteSize(%q) should fail", in)
		}
	}
}

func testApp(t *testing.T) *fiber.App {
	t.Helper()
	site.Store(&files)
	app := fiber.New(fiber.Config{
		CaseSensitive:   true,
		StrictRouting:   true,
		ErrorHandler:    onError,
		BodyLimit:       bodyLimit,
		ReadBufferSize:  readBufferSize,
		WriteBufferSize: writeBufferSize,
	})
	configureServer(app)
	app.All("/*", serve)
	return app
}

func doReq(t *testing.T, app *fiber.App, method, target string, hdr map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestValidatorsArePerEncoding(t *testing.T) {
	page := strings.Repeat("<p>the same line again and again</p>\n", 100)
	loadSite(t, 1<<20, map[string]string{
		"index.html": page, "style.css": strings.Repeat("body{color:red}", 80),
		"app.3f2a9c1b.js": "console.log(1)", "report-20201212.txt": "plain",
	})
	applyCSP("")
	app := testApp(t)

	get := func(target, ae string, extra map[string]string) *http.Response {
		h := map[string]string{}
		if ae != "" {
			h["Accept-Encoding"] = ae
		}
		for k, v := range extra {
			h[k] = v
		}
		return doReq(t, app, http.MethodGet, target, h)
	}
	plain := get("/", "identity", nil)
	gz := get("/", "gzip", nil)
	br := get("/", "br", nil)
	tags := []string{plain.Header.Get("ETag"), gz.Header.Get("ETag"), br.Header.Get("ETag")}
	if !strings.HasPrefix(tags[0], `"`) || strings.HasPrefix(tags[0], `W/`) {
		t.Fatalf("identity ETag should be strong: %q", tags[0])
	}
	if !strings.HasPrefix(tags[1], `W/"`) || !strings.HasSuffix(tags[1], `-gz"`) {
		t.Fatalf("gzip ETag: %q", tags[1])
	}
	if !strings.HasSuffix(tags[2], `-br"`) {
		t.Fatalf("brotli ETag: %q", tags[2])
	}
	if tags[0] == tags[1] || tags[1] == tags[2] || tags[0] == tags[2] {
		t.Fatalf("encodings share a validator: %v", tags)
	}
	lm := plain.Header.Get("Last-Modified")
	if !strings.HasSuffix(lm, " GMT") {
		t.Fatalf("Last-Modified: %q", lm)
	}
	if gz.Header.Get("Last-Modified") != lm || br.Header.Get("Last-Modified") != lm {
		t.Fatal("Last-Modified changed with the encoding")
	}
	if plain.Header.Get("Vary") != "Accept-Encoding" || br.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatal("compressed responses need Vary: Accept-Encoding")
	}

	status := func(resp *http.Response) int { return resp.StatusCode }
	if status(get("/", "br", map[string]string{"If-None-Match": tags[2]})) != http.StatusNotModified {
		t.Fatal("the brotli validator should 304")
	}
	if status(get("/", "br", map[string]string{"If-None-Match": tags[2][2:]})) != http.StatusNotModified {
		t.Fatal("a strong form of the brotli validator should 304")
	}
	list := `"zzz", ` + tags[2] + `, W/"yyy"`
	if status(get("/", "br", map[string]string{"If-None-Match": list})) != http.StatusNotModified {
		t.Fatal("one match in a list should 304")
	}
	if status(get("/", "br", map[string]string{"If-None-Match": "*"})) != http.StatusNotModified {
		t.Fatal("* should 304")
	}
	if status(get("/", "br", map[string]string{"If-None-Match": tags[1]})) != http.StatusOK {
		t.Fatal("the gzip validator must not 304 a brotli request")
	}
	if status(get("/", "identity", map[string]string{"If-None-Match": tags[2]})) != http.StatusOK {
		t.Fatal("the brotli validator must not 304 an identity request")
	}
	substring := `"x` + strings.Trim(tags[0], `"`) + `"`
	if status(get("/", "identity", map[string]string{"If-None-Match": substring})) != http.StatusOK {
		t.Fatal("a validator must match whole, not as a substring")
	}
	if status(get("/", "identity", map[string]string{"If-Modified-Since": lm})) != http.StatusNotModified {
		t.Fatal("If-Modified-Since of Last-Modified should 304")
	}
	if status(get("/", "identity", map[string]string{"If-Modified-Since": "Sat, 01 Jan 2000 00:00:00 GMT"})) != http.StatusOK {
		t.Fatal("an old If-Modified-Since should 200")
	}
	miss := get("/", "identity", map[string]string{"If-None-Match": `"nope"`, "If-Modified-Since": lm})
	if miss.StatusCode != http.StatusOK {
		t.Fatal("If-None-Match wins over If-Modified-Since")
	}
	notMod := get("/", "br", map[string]string{"If-None-Match": tags[2]})
	if notMod.Header.Get("ETag") != tags[2] || notMod.Header.Get("Last-Modified") != lm {
		t.Fatalf("304 validators: etag %q last-modified %q", notMod.Header.Get("ETag"), notMod.Header.Get("Last-Modified"))
	}
	if notMod.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatal("304 needs Vary: Accept-Encoding")
	}
	body, err := io.ReadAll(notMod.Body)
	if err != nil || len(body) != 0 {
		t.Fatalf("304 body: %q %v", body, err)
	}

	token := strings.Trim(string(files["style.css"].etag), `"`)
	asset := assetCC
	immutable := immutableCC
	if cc := get("/style.css", "identity", nil).Header.Get("Cache-Control"); cc != asset {
		t.Fatalf("plain asset cache: %q", cc)
	}
	if cc := get("/style.css?v=2", "identity", nil).Header.Get("Cache-Control"); cc != asset {
		t.Fatalf("wrong version stays an hour: %q", cc)
	}
	if cc := get("/style.css?v="+token+"x", "identity", nil).Header.Get("Cache-Control"); cc != asset {
		t.Fatalf("prefix of the version is not immutable: %q", cc)
	}
	versioned := get("/style.css?v="+token, "gzip", nil)
	if versioned.Header.Get("Cache-Control") != immutable {
		t.Fatalf("matching ?v= should be immutable: %q", versioned.Header.Get("Cache-Control"))
	}
	if versioned.Header.Get("ETag") != files["style.css"].etagGzString() && !strings.HasSuffix(versioned.Header.Get("ETag"), `-gz"`) {
		t.Fatalf("versioned gzip response ETag: %q", versioned.Header.Get("ETag"))
	}
	if cc := get("/style.css?a=1&v="+token, "identity", nil).Header.Get("Cache-Control"); cc != immutable {
		t.Fatalf("v among other parameters: %q", cc)
	}
	reval := get("/style.css?v="+token, "identity", map[string]string{"If-None-Match": string(files["style.css"].etag)})
	if reval.StatusCode != http.StatusNotModified || reval.Header.Get("Cache-Control") != immutable {
		t.Fatalf("304 of a versioned asset: %d %q", reval.StatusCode, reval.Header.Get("Cache-Control"))
	}
	if cc := get("/style.css?v=2", "identity", map[string]string{"If-None-Match": string(files["style.css"].etag)}).Header.Get("Cache-Control"); cc != asset {
		t.Fatalf("304 of a wrong version: %q", cc)
	}
	if cc := get("/app.3f2a9c1b.js", "identity", nil).Header.Get("Cache-Control"); cc != immutable {
		t.Fatalf("hashed filename: %q", cc)
	}
	if cc := get("/report-20201212.txt", "identity", nil).Header.Get("Cache-Control"); cc != asset {
		t.Fatalf("digits without a hex letter: %q", cc)
	}
	if cc := get("/", "identity", nil).Header.Get("Cache-Control"); cc != pageCC {
		t.Fatalf("html ignores ?v=: %q", cc)
	}
	if cc := get("/?v="+token, "identity", nil).Header.Get("Cache-Control"); cc != pageCC {
		t.Fatalf("html with ?v= stays a page: %q", cc)
	}
	if !strings.Contains(string(cspHeader), "default-src 'self'") || bytes.Contains(cspHeader, []byte("wasm-unsafe-eval")) {
		t.Fatalf("default CSP: %s", cspHeader)
	}
	if plain.Header.Get("Content-Security-Policy") == "" || strings.Contains(plain.Header.Get("Content-Security-Policy"), "wasm-unsafe-eval") {
		t.Fatalf("response CSP: %q", plain.Header.Get("Content-Security-Policy"))
	}
}

func (f *file) etagGzString() string { return string(f.etagGz) }

func TestARequestCannotLeaveTheSite(t *testing.T) {
	root := loadSite(t, 1<<20, map[string]string{"index.html": "home", "about/index.html": "about"})
	applyCSP("off")
	app := testApp(t)
	for _, target := range []string{"/../etc/passwd", "/about/../../etc/passwd", "/%2e%2e/etc/passwd", "/index.html/../../etc/passwd"} {
		resp := doReq(t, app, http.MethodGet, target, nil)
		body, _ := io.ReadAll(resp.Body)
		if bytes.Contains(body, []byte("root:")) || (resp.StatusCode == http.StatusOK && string(body) != "home" && string(body) != "about") {
			t.Fatalf("%s escaped the site: %d %q", target, resp.StatusCode, body)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "favicon.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	files = load(root, files)
	app = testApp(t)
	favicon := doReq(t, app, http.MethodGet, "/Favicon.ICO", nil)
	if favicon.StatusCode != http.StatusMovedPermanently || favicon.Header.Get("Location") != "/favicon.png" {
		t.Fatalf("favicon redirect: %d %q", favicon.StatusCode, favicon.Header.Get("Location"))
	}
}

func TestFingerprintedNamesAndCSP(t *testing.T) {
	if !fingerprinted("assets/main.0a1b2c3d4e.css") || !fingerprinted("a-deadbeef12.js") {
		t.Fatal("a hex token of 8 or more should count")
	}
	for _, name := range []string{"a.12345678.js", "a-abcdefab.js", "index.html", "a.1b2c.js"} {
		if fingerprinted(name) {
			t.Fatalf("%s should not be immutable", name)
		}
	}
	if !bytes.Equal(parseCSP(""), []byte(contentSecurityPolicy)) || bytes.Contains([]byte(contentSecurityPolicy), []byte("wasm-unsafe-eval")) {
		t.Fatal("the built-in policy changed")
	}
	if !bytes.Equal(parseCSP("strict"), []byte(strictContentSecurityPolicy)) || bytes.Contains([]byte(strictContentSecurityPolicy), []byte("unsafe-inline")) {
		t.Fatal("strict policy")
	}
	if parseCSP("off") != nil {
		t.Fatal("CSP=off should send no policy")
	}
	if string(parseCSP("default-src 'self'")) != "default-src 'self'" {
		t.Fatal("a custom policy should be kept")
	}
	if !bytes.Equal(parseCSP("a\r\nset-cookie: x"), []byte(contentSecurityPolicy)) {
		t.Fatal("a policy with a new line must fall back")
	}
}

func TestRangesUseTheStrongValidatorOrTheDate(t *testing.T) {
	body := strings.Repeat("v", 1000)
	loadSite(t, 1<<20, map[string]string{"video.bin": body})
	applyCSP("")
	app := testApp(t)
	f := files["video.bin"]
	full := doReq(t, app, http.MethodGet, "/video.bin", nil)
	if full.StatusCode != http.StatusOK || full.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("full: %d %q", full.StatusCode, full.Header.Get("Accept-Ranges"))
	}
	part := doReq(t, app, http.MethodGet, "/video.bin", map[string]string{"Range": "bytes=0-9", "If-Range": string(f.etag)})
	got, _ := io.ReadAll(part.Body)
	if part.StatusCode != http.StatusPartialContent || string(got) != body[:10] {
		t.Fatalf("If-Range etag: %d %q", part.StatusCode, got)
	}
	dated := doReq(t, app, http.MethodGet, "/video.bin", map[string]string{"Range": "bytes=0-9", "If-Range": string(f.lastModified)})
	got, _ = io.ReadAll(dated.Body)
	if dated.StatusCode != http.StatusPartialContent || string(got) != body[:10] {
		t.Fatalf("If-Range date: %d %q", dated.StatusCode, got)
	}
	weak := doReq(t, app, http.MethodGet, "/video.bin", map[string]string{"Range": "bytes=0-9", "If-Range": "W/" + string(f.etag)})
	got, _ = io.ReadAll(weak.Body)
	if weak.StatusCode != http.StatusOK || string(got) != body {
		t.Fatalf("a weak If-Range must send the whole file: %d %d bytes", weak.StatusCode, len(got))
	}
}

func TestOneAddressCannotHoldEveryConnection(t *testing.T) {
	c := &ipCounter{limit: 2}
	a, b := net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2")
	if !c.take(a) || !c.take(a) || c.take(a) {
		t.Fatal("the third connection from one address should be refused")
	}
	if !c.take(b) {
		t.Fatal("another address is unaffected")
	}
	c.release(a)
	if !c.take(a) || c.take(a) {
		t.Fatal("a slot should free when the connection closes")
	}
	local := net.ParseIP("127.0.0.1")
	for i := 0; i < 5; i++ {
		if !c.take(local) {
			t.Fatal("loopback is exempt")
		}
	}
	c.release(a)
	c.release(a)
	c.release(b)
	if len(c.n) != 0 {
		t.Fatalf("counts left behind: %v", c.n)
	}

	left, right := net.Pipe()
	defer left.Close()
	ip := net.ParseIP("192.0.2.9")
	ln := &chanListener{ch: make(chan net.Conn, 2), addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}}
	limited := &ipLimitListener{Listener: ln, ctr: &ipCounter{limit: 1}}
	ln.ch <- addrConn{Conn: right, addr: &net.TCPAddr{IP: ip, Port: 9}}
	held, err := limited.Accept()
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer server.Close()
	loop, loopServer := net.Pipe()
	defer loop.Close()
	defer loopServer.Close()
	got := make(chan net.Conn, 1)
	go func() {
		c, err := limited.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		got <- c
	}()
	ln.ch <- addrConn{Conn: server, addr: &net.TCPAddr{IP: ip, Port: 10}}
	ln.ch <- addrConn{Conn: loopServer, addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 11}}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	msg, err := io.ReadAll(client)
	if err != nil && !strings.Contains(err.Error(), "deadline") && !strings.Contains(err.Error(), "closed") {
		t.Fatal(err)
	}
	if !bytes.Contains(msg, []byte("503")) {
		t.Fatalf("overload response: %q", msg)
	}
	select {
	case c := <-got:
		c.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("loopback should still be accepted")
	}
	held.Close()
	left.Close()
}

func TestKeepAliveRequestLimit(t *testing.T) {
	app := fiber.New()
	configureServer(app)
	if app.Server().MaxRequestsPerConn != maxRequestsPerConn || maxRequestsPerConn != 100_000 {
		t.Fatalf("max requests per connection: %d", app.Server().MaxRequestsPerConn)
	}
}

func TestSIGHUPReloadsFiles(t *testing.T) {
	if os.Getenv("WEB_TEST_CHILD") == "1" {
		main()
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("SIGHUP reload is handled on Linux")
	}
	root := t.TempDir()
	index := filepath.Join(root, "index.html")
	if err := os.WriteFile(index, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSIGHUPReloadsFiles$")
	cmd.Env = append(os.Environ(), "WEB_TEST_CHILD=1", "ROOT="+root, "PORT="+port, "MODE=cache-all")
	var log safeBuf
	cmd.Stdout = &log
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_, _ = cmd.Process.Wait()
		}
	}()
	url := "http://127.0.0.1:" + port + "/"
	if !waitBody(url, "one", 10*time.Second) {
		t.Fatalf("server did not serve the first page:\n%s", log.String())
	}
	if err := os.WriteFile(index, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if !waitBody(url, "two", 10*time.Second) {
		t.Fatalf("SIGHUP did not reload the page:\n%s", log.String())
	}
}

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitBody(url, want string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) == want {
				return true
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	return false
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

type chanListener struct {
	ch   chan net.Conn
	addr net.Addr
}

func (l *chanListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l *chanListener) Close() error { return nil }

func (l *chanListener) Addr() net.Addr { return l.addr }

type addrConn struct {
	net.Conn
	addr net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.addr }
