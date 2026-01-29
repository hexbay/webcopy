package clone

import (
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

func rewriteHTML(html, baseURL string, urlToLocal map[string]string) (string, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return "", err
	}

	// src/href
	attrs := []struct {
		sel  string
		attr string
	}{
		{"script[src]", "src"},
		{"link[href]", "href"},
		{"img[src]", "src"},
		{"source[src]", "src"},
		{"iframe[src]", "src"},
		{"audio[src]", "src"},
		{"video[src]", "src"},
	}

	for _, a := range attrs {
		doc.Find(a.sel).Each(func(_ int, s *goquery.Selection) {
			v, ok := s.Attr(a.attr)
			if !ok || shouldSkipURL(v) {
				return
			}
			s.SetAttr(a.attr, replaceIfMapped(v, baseURL, urlToLocal))
		})
	}

	// srcset
	doc.Find("img[srcset], source[srcset]").Each(func(_ int, s *goquery.Selection) {
		v, ok := s.Attr("srcset")
		if !ok {
			return
		}
		s.SetAttr("srcset", rewriteSrcset(v, baseURL, urlToLocal))
	})

	// inline style url(...)
	doc.Find("[style]").Each(func(_ int, s *goquery.Selection) {
		v, ok := s.Attr("style")
		if !ok {
			return
		}
		s.SetAttr("style", rewriteCSSURLs(v, baseURL, urlToLocal))
	})

	out, err := doc.Html()
	if err != nil {
		return "", err
	}
	return out, nil
}

func rewriteSrcset(srcset, baseURL string, urlToLocal map[string]string) string {
	parts := strings.Split(srcset, ",")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		fields := strings.Fields(p)
		if len(fields) == 0 {
			continue
		}
		fields[0] = replaceIfMapped(fields[0], baseURL, urlToLocal)
		parts[i] = strings.Join(fields, " ")
	}
	return strings.Join(parts, ", ")
}

var cssURLRe = regexp.MustCompile(`(?i)url\(([^\)]+)\)`) // url('...') / url("...") / url(...)

func rewriteCSSURLs(cssText, baseURL string, urlToLocal map[string]string) string {
	return cssURLRe.ReplaceAllStringFunc(cssText, func(m string) string {
		// extract inside url(...)
		inner := strings.TrimSpace(m[len("url(") : len(m)-1])
		inner = strings.Trim(inner, "\"'")
		if shouldSkipURL(inner) {
			return m
		}
		mapped := replaceIfMapped(inner, baseURL, urlToLocal)
		return "url(\"" + mapped + "\")"
	})
}

func rewriteAssetsInPlace(assetsDir, baseURL string, urlToLocal map[string]string) error {
	// optional: for CSS files, rewrite url(...) if the referenced URL is mapped.
	// keep it best-effort; if parse fails, leave as-is.
	return walkFiles(assetsDir, func(p string, data []byte) ([]byte, bool) {
		if !strings.HasSuffix(strings.ToLower(p), ".css") {
			return nil, false
		}
		rewritten := rewriteCSSURLs(string(data), baseURL, urlToLocal)
		return []byte(rewritten), true
	})
}
