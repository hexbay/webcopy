package clone

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"io"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

type Config struct {
	URL     string
	OutZip  string
	Browser string
	Proxy   string
	Headless bool
	Layout  string
	Trace   bool
	Wait    time.Duration
	Timeout time.Duration
	Headers []string
	Cookies []string
}

type capturedResource struct {
	URL        string
	Status     int64
	MimeType   string
	Body       []byte
	FromDisk   bool
	LocalPath  string
	ResourceTy network.ResourceType
}

type responseMeta struct {
	URL        string
	Status     int64
	MimeType   string
	ResourceTy network.ResourceType
}

type captureState struct {
	mu sync.Mutex

	byURL map[string]*capturedResource
	meta  map[network.RequestID]responseMeta
	trace bool
	execCtx context.Context

	statusCount map[int64]int
	bodyWg      sync.WaitGroup

	inflight int
	idleCh   chan struct{}
	idleOnce sync.Once
	quietDur time.Duration
	lastBusy time.Time
}

func Run(cfg Config) error {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.Wait > 0 && cfg.Timeout <= cfg.Wait {
		// 避免固定等待被总超时提前打断。
		cfg.Timeout = cfg.Wait + 30*time.Second
		if cfg.Trace {
			log.Printf("adjust timeout to %s (wait=%s)", cfg.Timeout.String(), cfg.Wait.String())
		}
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme == "" {
		return errors.New("url missing scheme (http/https)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", cfg.Headless),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
	)
	if strings.TrimSpace(cfg.Proxy) != "" {
		allocOpts = append(allocOpts, chromedp.ProxyServer(cfg.Proxy))
	}
	if exe := resolveBrowserExe(cfg.Browser); exe != "" {
		allocOpts = append(allocOpts, chromedp.ExecPath(exe))
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, allocOpts...)
	defer allocCancel()

	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	defer browserCancel()

	st := &captureState{
		byURL:    map[string]*capturedResource{},
		meta:     map[network.RequestID]responseMeta{},
		trace:    cfg.Trace,
		execCtx:  browserCtx,
		statusCount: map[int64]int{},
		idleCh:   make(chan struct{}),
		quietDur: 1200 * time.Millisecond,
		lastBusy: time.Now(),
	}

	setupNetworkCapture(browserCtx, st)

	actions := []chromedp.Action{
		network.Enable(),
		network.SetCacheDisabled(true),
	}

	if len(cfg.Headers) > 0 {
		h, err := parseHeaders(cfg.Headers)
		if err != nil {
			return err
		}
		actions = append(actions, network.SetExtraHTTPHeaders(h))
	}

	if len(cfg.Cookies) > 0 {
		cookieActions, err := cookiesToActions(cfg.Cookies)
		if err != nil {
			return err
		}
		actions = append(actions, cookieActions...)
	}

	actions = append(actions,
		chromedp.Navigate(cfg.URL),
		chromedp.WaitReady("body", chromedp.ByQuery),
	)

	if err := chromedp.Run(browserCtx, actions...); err != nil {
		return fmt.Errorf("navigate failed: %w", err)
	}

	// 先在页面 ready 后立即保存一份 HTML，避免后续等待/超时导致拿不到最终 HTML。
	var htmlReady string
	_ = chromedp.Run(browserCtx, chromedp.OuterHTML("html", &htmlReady, chromedp.ByQuery))

	// 等待策略：
	// - cfg.Wait > 0: 最大采集窗口，默认等满 wait（避免 idle 判断过早导致资源没抓全）
	// - cfg.Wait == 0: 等待 network idle（仍受总超时 ctx 约束）
	if cfg.Wait > 0 {
		t := time.NewTimer(cfg.Wait)
		defer t.Stop()
		select {
		case <-t.C:
			// 达到最大等待时间，继续执行
		case <-ctx.Done():
			// 总超时到了，继续执行（尽量打包已收集内容）
			if cfg.Trace {
				log.Printf("overall timeout reached during wait: %v", ctx.Err())
			}
		}
	} else {
		select {
		case <-st.idleCh:
		case <-ctx.Done():
			if cfg.Trace {
				log.Printf("overall timeout reached while waiting for network idle: %v", ctx.Err())
			}
		}
	}

	var html string
	if err := chromedp.Run(browserCtx, chromedp.OuterHTML("html", &html, chromedp.ByQuery)); err != nil {
		// 不因超时直接退出，回退到 ready 时的 HTML。
		if htmlReady != "" {
			html = htmlReady
			if cfg.Trace {
				log.Printf("get html failed (%v), fallback to ready html", err)
			}
		} else {
			return fmt.Errorf("get html failed: %w", err)
		}
	}

	// 等待所有 response body 抓取完成，避免异步抓取未落盘就开始打包。
	bodyDone := make(chan struct{})
	go func() {
		st.bodyWg.Wait()
		close(bodyDone)
	}()
	select {
	case <-bodyDone:
	case <-ctx.Done():
		if cfg.Trace {
			log.Printf("overall timeout reached while waiting for response bodies: %v", ctx.Err())
		}
	}

	workDir, err := os.MkdirTemp("", "webcopy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	urlToLocal := map[string]string{}
	if err := st.persistAssetsToWorkDir(workDir, cfg.URL, cfg.Layout, urlToLocal); err != nil {
		return err
	}

	rewritten, err := rewriteHTML(html, cfg.URL, urlToLocal)
	if err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(workDir, "index.html"), []byte(rewritten), 0o644); err != nil {
		return err
	}

	if err := rewriteAssetsInPlace(workDir, cfg.URL, urlToLocal); err != nil {
		return err
	}

	if cfg.Trace {
		st.printSummary()
	}

	return zipDir(workDir, cfg.OutZip)
}

func resolveBrowserExe(explicit string) string {
	if explicit != "" {
		if fileExists(explicit) {
			return explicit
		}
		return explicit
	}
	if runtime.GOOS != "windows" {
		return ""
	}

	// Windows 常见安装路径优先级：Chrome -> Edge
	localAppData := os.Getenv("LOCALAPPDATA")
	programFiles := os.Getenv("ProgramFiles")
	programFilesX86 := os.Getenv("ProgramFiles(x86)")

	candidates := []string{}
	if localAppData != "" {
		candidates = append(candidates,
			filepath.Join(localAppData, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(localAppData, "Microsoft", "Edge", "Application", "msedge.exe"),
		)
	}
	if programFiles != "" {
		candidates = append(candidates,
			filepath.Join(programFiles, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(programFiles, "Microsoft", "Edge", "Application", "msedge.exe"),
		)
	}
	if programFilesX86 != "" {
		candidates = append(candidates,
			filepath.Join(programFilesX86, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(programFilesX86, "Microsoft", "Edge", "Application", "msedge.exe"),
		)
	}

	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	return ""
}

func setupNetworkCapture(ctx context.Context, st *captureState) {
	chromedp.ListenTarget(ctx, func(ev any) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			st.markBusy()
			st.incInflight()
			if st.trace {
				u := normalizeURL(e.Request.URL)
				log.Printf("REQ  %s  %s", e.Type, u)
			}
		case *network.EventResponseReceived:
			u := normalizeURL(e.Response.URL)
			if shouldSkipURL(u) {
				return
			}
			status := int64(e.Response.Status)
			st.bumpStatus(status)
			if st.trace {
				log.Printf("RESP %d  %s  %s", status, e.Type, u)
				// 打印 Set-Cookie，便于定位风控/会话 cookie 是否下发。
				if e.Response.Headers != nil {
					if sc, ok := e.Response.Headers["set-cookie"]; ok {
						log.Printf("SET-COOKIE %s  %v", u, sc)
					} else if sc, ok := e.Response.Headers["Set-Cookie"]; ok {
						log.Printf("SET-COOKIE %s  %v", u, sc)
					}
				}
			}
			// 只存元信息，body 在 LoadingFinished 时抓。
			st.mu.Lock()
			st.meta[e.RequestID] = responseMeta{
				URL:        u,
				Status:     status,
				MimeType:   strings.TrimSpace(e.Response.MimeType),
				ResourceTy: e.Type,
			}
			st.mu.Unlock()
		case *network.EventLoadingFinished:
			st.decInflight()
			st.bodyWg.Add(1)
			go func(requestID network.RequestID) {
				defer st.bodyWg.Done()
				_ = st.tryCaptureResponseBody(requestID)
			}(e.RequestID)
		case *network.EventLoadingFailed:
			if st.trace {
				u := ""
				st.mu.Lock()
				if m, ok := st.meta[e.RequestID]; ok {
					u = m.URL
				}
				st.mu.Unlock()
				if u == "" {
					log.Printf("FAIL %s", e.ErrorText)
				} else {
					log.Printf("FAIL %s  %s", e.ErrorText, u)
				}
			}
			st.decInflight()
		}
	})
}

func (st *captureState) bumpStatus(code int64) {
	st.mu.Lock()
	st.statusCount[code] = st.statusCount[code] + 1
	st.mu.Unlock()
}

func (st *captureState) printSummary() {
	st.mu.Lock()
	defer st.mu.Unlock()

	log.Printf("---- SUMMARY ----")
	log.Printf("saved_resources=%d", len(st.byURL))
	log.Printf("status_codes=%d", len(st.statusCount))
	for code, n := range st.statusCount {
		log.Printf("status %d: %d", code, n)
	}
}

func (st *captureState) markBusy() {
	st.mu.Lock()
	st.lastBusy = time.Now()
	st.mu.Unlock()
}

func (st *captureState) incInflight() {
	st.mu.Lock()
	st.inflight++
	st.mu.Unlock()
}

func (st *captureState) decInflight() {
	st.mu.Lock()
	if st.inflight > 0 {
		st.inflight--
	}
	inflight := st.inflight
	lastBusy := st.lastBusy
	quiet := st.quietDur
	st.mu.Unlock()

	if inflight != 0 {
		return
	}

	go func() {
		t := time.NewTimer(quiet)
		defer t.Stop()
		<-t.C

		st.mu.Lock()
		inflight2 := st.inflight
		lastBusy2 := st.lastBusy
		st.mu.Unlock()

		if inflight2 == 0 && time.Since(lastBusy2) >= quiet {
			st.idleOnce.Do(func() { close(st.idleCh) })
		}
	}()

	_ = lastBusy
}

func (st *captureState) tryCaptureResponseBody(requestID network.RequestID) error {
	st.mu.Lock()
	meta, ok := st.meta[requestID]
	st.mu.Unlock()
	if !ok {
		if st.trace {
			log.Printf("BODY skip (no meta) requestID=%s", requestID)
		}
		return nil
	}
	if meta.Status < 200 || meta.Status >= 300 {
		if st.trace {
			log.Printf("BODY skip (status=%d) %s", meta.Status, meta.URL)
		}
		return nil
	}
	if meta.ResourceTy == network.ResourceTypeXHR || meta.ResourceTy == network.ResourceTypeFetch || meta.ResourceTy == network.ResourceTypeWebSocket {
		if st.trace {
			log.Printf("BODY skip (resource=%s) %s", meta.ResourceTy, meta.URL)
		}
		return nil
	}
	if !isProbablyStaticContentType(meta.MimeType) {
		if st.trace {
			log.Printf("BODY skip (mime=%q) %s", meta.MimeType, meta.URL)
		}
		return nil
	}

	var body []byte
	err := chromedp.Run(st.execCtx, chromedp.ActionFunc(func(ctx context.Context) error {
		b, err := network.GetResponseBody(requestID).Do(ctx)
		if err != nil {
			return err
		}
		body = b
		return nil
	}))
	if err != nil {
		if st.trace {
			log.Printf("BODY error %s: %v", meta.URL, err)
		}
		return nil
	}
	if len(body) == 0 {
		if st.trace {
			log.Printf("BODY empty %s", meta.URL)
		}
		return nil
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if _, exists := st.byURL[meta.URL]; exists {
		return nil
	}
	st.byURL[meta.URL] = &capturedResource{
		URL:        meta.URL,
		Status:     meta.Status,
		MimeType:   meta.MimeType,
		Body:       copyBytes(body),
		ResourceTy: meta.ResourceTy,
	}
	if st.trace {
		log.Printf("BODY ok (%d bytes) %s", len(body), meta.URL)
	}
	return nil
}

func (st *captureState) persistAssetsToWorkDir(workDir string, baseURL string, layout string, urlToLocal map[string]string) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if layout == "" {
		layout = "path"
	}

	for u, r := range st.byURL {
		if r == nil || len(r.Body) == 0 {
			continue
		}
		rel := ""
		switch strings.ToLower(strings.TrimSpace(layout)) {
		case "hash":
			lp := r.LocalPath
			if lp == "" {
				lp = fileNameForURL(u, r.MimeType)
			}
			rel = filepath.ToSlash(filepath.Join("assets", lp))
		default:
			rel = resourcePathLayout(baseURL, u, r.MimeType)
		}

		abs := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(abs, r.Body, 0o644); err != nil {
			return err
		}
		urlToLocal[u] = rel
	}
	return nil
}

func resourcePathLayout(baseURL string, rawURL string, mimeType string) string {
	bu, err := url.Parse(baseURL)
	if err != nil {
		return filepath.ToSlash(filepath.Join("assets", fileNameForURL(rawURL, mimeType)))
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return filepath.ToSlash(filepath.Join("assets", fileNameForURL(rawURL, mimeType)))
	}

	cleanPath := path.Clean(u.Path)
	if cleanPath == "." || cleanPath == "/" {
		cleanPath = "/index"
	}
	if strings.HasPrefix(cleanPath, "../") {
		cleanPath = "/index"
	}

	// 缺少扩展名时，尽量按 mime 补一个
	if path.Ext(cleanPath) == "" {
		ext := extFromMimeOrURL(mimeType, rawURL)
		if ext != "" {
			cleanPath = cleanPath + ext
		}
	}

	// 对带 query 的资源追加 hash，避免同一路径不同 query 相互覆盖
	if u.RawQuery != "" {
		h := sha1.Sum([]byte(rawURL))
		suf := hex.EncodeToString(h[:])[:8]
		ext := path.Ext(cleanPath)
		base := strings.TrimSuffix(cleanPath, ext)
		cleanPath = base + "." + suf + ext
	}

	cleanPath = strings.TrimPrefix(cleanPath, "/")
	if cleanPath == "" {
		cleanPath = "index.html"
	}

	if strings.EqualFold(u.Host, bu.Host) || u.Host == "" {
		return filepath.ToSlash(cleanPath)
	}
	// 跨域资源放到 _ext/<host>/...
	return filepath.ToSlash(filepath.Join("_ext", u.Host, cleanPath))
}

func fileNameForURL(rawURL, mimeType string) string {
	h := sha1.Sum([]byte(rawURL))
	base := hex.EncodeToString(h[:])
	ext := extFromMimeOrURL(mimeType, rawURL)
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	if ext == "" {
		ext = ".bin"
	}
	return base + ext
}

func extFromMimeOrURL(mimeType, rawURL string) string {
	if mimeType != "" {
		if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
			return exts[0]
		}
	}
	if u, err := url.Parse(rawURL); err == nil {
		ext := path.Ext(u.Path)
		if ext != "" {
			return ext
		}
	}
	return ""
}

func zipDir(dir, outZip string) error {
	f, err := os.Create(outZip)
	if err != nil {
		return err
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	defer zw.Close()

	return filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name = rel
		h.Method = zip.Deflate

		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		rf, err := os.Open(p)
		if err != nil {
			return err
		}
		defer rf.Close()
		_, err = io.Copy(w, rf)
		return err
	})
}

func parseHeaders(headerArgs []string) (network.Headers, error) {
	h := network.Headers{}
	for _, hv := range headerArgs {
		idx := strings.Index(hv, ":")
		if idx <= 0 {
			return nil, fmt.Errorf("invalid header: %q, want Key: Value", hv)
		}
		k := strings.TrimSpace(hv[:idx])
		v := strings.TrimSpace(hv[idx+1:])
		if k == "" {
			return nil, fmt.Errorf("invalid header: %q", hv)
		}
		h[k] = v
	}
	return h, nil
}

func cookiesToActions(cookieArgs []string) ([]chromedp.Action, error) {
	var acts []chromedp.Action
	for _, c := range cookieArgs {
		ck, err := parseCookieArg(c)
		if err != nil {
			return nil, err
		}
		act := network.SetCookie(ck.Name, ck.Value)
		if ck.Domain != "" {
			act = act.WithDomain(ck.Domain)
		}
		if ck.Path != "" {
			act = act.WithPath(ck.Path)
		}
		if ck.Secure {
			act = act.WithSecure(true)
		}
		if ck.HTTPOnly {
			act = act.WithHTTPOnly(true)
		}
		acts = append(acts, act)
	}
	return acts, nil
}

type cookieSpec struct {
	Name     string
	Value    string
	Domain   string
	Path     string
	Secure   bool
	HTTPOnly bool
}

func parseCookieArg(s string) (cookieSpec, error) {
	// format: name=value; Domain=example.com; Path=/; Secure; HttpOnly
	parts := strings.Split(s, ";")
	if len(parts) == 0 {
		return cookieSpec{}, fmt.Errorf("invalid cookie: %q", s)
	}
	kv := strings.TrimSpace(parts[0])
	idx := strings.Index(kv, "=")
	if idx <= 0 {
		return cookieSpec{}, fmt.Errorf("invalid cookie: %q", s)
	}
	ck := cookieSpec{
		Name:  strings.TrimSpace(kv[:idx]),
		Value: strings.TrimSpace(kv[idx+1:]),
		Path:  "/",
	}
	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.EqualFold(p, "Secure") {
			ck.Secure = true
			continue
		}
		if strings.EqualFold(p, "HttpOnly") {
			ck.HTTPOnly = true
			continue
		}
		idx2 := strings.Index(p, "=")
		if idx2 <= 0 {
			continue
		}
		k := strings.TrimSpace(p[:idx2])
		v := strings.TrimSpace(p[idx2+1:])
		switch {
		case strings.EqualFold(k, "Domain"):
			ck.Domain = v
		case strings.EqualFold(k, "Path"):
			ck.Path = v
		}
	}
	if ck.Name == "" {
		return cookieSpec{}, fmt.Errorf("invalid cookie: %q", s)
	}
	return ck, nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func copyBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func mustAbsURL(baseStr, ref string) string {
	b, err := url.Parse(baseStr)
	if err != nil {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(u).String()
}

func replaceIfMapped(raw string, baseURL string, urlToLocal map[string]string) string {
	abs := mustAbsURL(baseURL, raw)
	if v, ok := urlToLocal[abs]; ok {
		return v
	}
	return raw
}

func normalizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Fragment = ""
	return u.String()
}

func isProbablyStaticContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	if ct == "" {
		return false
	}
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	if strings.HasPrefix(ct, "application/") {
		return true
	}
	if strings.HasPrefix(ct, "image/") {
		return true
	}
	if strings.HasPrefix(ct, "font/") {
		return true
	}
	if strings.HasPrefix(ct, "application/octet-stream") {
		return true
	}
	return false
}

func shouldSkipURL(u string) bool {
	lu := strings.ToLower(strings.TrimSpace(u))
	if lu == "" {
		return true
	}
	if strings.HasPrefix(lu, "data:") || strings.HasPrefix(lu, "blob:") {
		return true
	}
	return false
}
