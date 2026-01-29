package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"webcopy/internal/clone"
)

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	var (
		urlStr  string
		outPath string
		browser string
		proxy   string
		headless bool
		layout  string
		trace   bool
		wait    time.Duration
		timeout time.Duration
		headers multiFlag
		cookies multiFlag
	)

	flag.StringVar(&urlStr, "url", "", "target url")
	flag.StringVar(&outPath, "out", "site.zip", "output zip path")
	flag.StringVar(&browser, "browser", "", "browser executable path (optional)")
	flag.StringVar(&proxy, "proxy", "", "proxy server (e.g. http://127.0.0.1:7890 or socks5://127.0.0.1:1080)")
	flag.BoolVar(&headless, "headless", true, "run browser in headless mode")
	flag.StringVar(&layout, "layout", "path", "asset layout: path (keep original paths) or hash")
	flag.BoolVar(&trace, "trace", false, "print all requests and response status")
	flag.DurationVar(&wait, "wait", 0, "fixed wait after page ready (e.g. 5s, 2m); when set, will skip network idle wait")
	flag.DurationVar(&timeout, "timeout", 60*time.Second, "overall timeout")
	flag.Var(&headers, "header", "extra header, can be repeated, format: Key: Value")
	flag.Var(&cookies, "cookie", "cookie, can be repeated. format: name=value; Domain=example.com; Path=/; Secure")
	flag.Parse()

	if urlStr == "" {
		fmt.Fprintln(os.Stderr, "missing --url")
		os.Exit(2)
	}

	cfg := clone.Config{
		URL:     urlStr,
		OutZip:  outPath,
		Browser: browser,
		Proxy:   proxy,
		Headless: headless,
		Layout:  layout,
		Trace:   trace,
		Wait:    wait,
		Timeout: timeout,
		Headers: headers,
		Cookies: cookies,
	}

	if err := clone.Run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}
