package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ladder/pkg/ruleset"

	"github.com/PuerkitoBio/goquery"
	"github.com/gofiber/fiber/v2"
)

// FlareSolverrRequest represents the request structure for FlareSolverr API
type FlareSolverrRequest struct {
	Cmd        string `json:"cmd"`
	URL        string `json:"url"`
	MaxTimeout int    `json:"maxTimeout"`
}

// FlareSolverrResponse represents the response structure from FlareSolverr API
type FlareSolverrResponse struct {
	Solution struct {
		URL     string `json:"url"`
		Status  int    `json:"status"`
		Cookies []struct {
			Name     string  `json:"name"`
			Value    string  `json:"value"`
			Domain   string  `json:"domain"`
			Path     string  `json:"path"`
			Expires  float64 `json:"expires"`
			Size     int     `json:"size"`
			HTTPOnly bool    `json:"httpOnly"`
			Secure   bool    `json:"secure"`
			Session  bool    `json:"session"`
			SameSite string  `json:"sameSite"`
		} `json:"cookies"`
		Response string            `json:"response"`
		Headers  map[string]string `json:"headers"`
	} `json:"solution"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

var (
	UserAgent        = getenv("USER_AGENT", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)")
	ForwardedFor     = getenv("X_FORWARDED_FOR", "66.249.66.1")
	flareSolverrHost = os.Getenv("FLARESOLVERR_HOST")
	rulesSet         = ruleset.NewRulesetFromEnv()
	allowedDomains   = []string{}
	defaultTimeout   = 15 // in seconds
	basePath         = normalizeBasePath(os.Getenv("BASE_PATH"))
)

func normalizeBasePath(p string) string {
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

func init() {
	allowedDomains = strings.Split(os.Getenv("ALLOWED_DOMAINS"), ",")
	if os.Getenv("ALLOWED_DOMAINS_RULESET") == "true" {
		allowedDomains = append(allowedDomains, rulesSet.Domains()...)
	}
	if timeoutStr := os.Getenv("HTTP_TIMEOUT"); timeoutStr != "" {
		defaultTimeout, _ = strconv.Atoi(timeoutStr)
	}
}

// extracts a URL from the request ctx. If the URL in the request
// is a relative path, it reconstructs the full URL using the referer header.
func extractUrl(c *fiber.Ctx) (string, error) {
	// try to extract url-encoded
	reqUrl, err := url.QueryUnescape(c.Params("*"))
	if err != nil {
		// fallback
		reqUrl = c.Params("*")
	}

	// Extract the actual path from req ctx
	urlQuery, err := url.Parse(reqUrl)
	if err != nil {
		return "", fmt.Errorf("error parsing request URL '%s': %v", reqUrl, err)
	}

	isRelativePath := urlQuery.Scheme == ""

	// eg: https://localhost:8080/images/foobar.jpg -> https://realsite.com/images/foobar.jpg
	if isRelativePath {
		// The path is on our own origin, so the only thing that says which
		// site it belongs to is the referer. Without one there is nothing to
		// resolve it against, and handing the path back unchanged only defers
		// the failure to the HTTP client, which reports it as the unhelpful
		// `unsupported protocol scheme ""`.
		referer := c.Get("referer")
		if referer == "" {
			return "", fmt.Errorf("cannot resolve relative path '%s': request has no referer to resolve it against", reqUrl)
		}

		// Parse the referer URL from the request header.
		refererUrl, err := url.Parse(referer)
		if err != nil {
			return "", fmt.Errorf("error parsing referer URL from req: '%s': %v", reqUrl, err)
		}

		// Extract the real url from referer path. Under BASE_PATH the proxied
		// URL sits after the base path rather than at the root.
		refererPath := strings.TrimPrefix(refererUrl.Path, basePath)
		realUrl, err := url.Parse(strings.TrimPrefix(refererPath, "/"))
		if err != nil {
			return "", fmt.Errorf("error parsing real URL from referer '%s': %v", refererUrl.Path, err)
		}

		// A referer that is not itself a proxied page - the form at /, a bare
		// origin, another site - carries no host to borrow.
		if realUrl.Scheme == "" || realUrl.Host == "" {
			return "", fmt.Errorf("cannot resolve relative path '%s': referer '%s' does not contain a proxied URL", reqUrl, referer)
		}

		// reconstruct the full URL using the referer's scheme, host, and the relative path / queries
		fullUrl := &url.URL{
			Scheme:   realUrl.Scheme,
			Host:     realUrl.Host,
			Path:     urlQuery.Path,
			RawQuery: urlQuery.RawQuery,
		}

		if os.Getenv("LOG_URLS") == "true" {
			log.Printf("modified relative URL: '%s' -> '%s'", reqUrl, fullUrl.String())
		}
		return fullUrl.String(), nil

	}

	// default behavior:
	// eg: https://localhost:8080/https://realsite.com/images/foobar.jpg -> https://realsite.com/images/foobar.jpg
	if urlQuery.Scheme != "http" && urlQuery.Scheme != "https" {
		return "", fmt.Errorf("cannot proxy request URL '%s': unsupported scheme '%s'", reqUrl, urlQuery.Scheme)
	}
	if urlQuery.Host == "" {
		return "", fmt.Errorf("cannot proxy request URL '%s': no host", reqUrl)
	}
	return urlQuery.String(), nil
}

// staticAsset matches paths that are not pages. They are fetched directly,
// because FlareSolverr's browser would return them wrapped in an HTML page.
var staticAsset = regexp.MustCompile(`(?i)\.(css|js|mjs|map|json|xml|png|jpe?g|gif|webp|avif|svg|ico|bmp|woff2?|ttf|otf|eot|mp4|webm|mp3|m4a|pdf|zip)$`)

// getFlareSolverrPage returns the page as FlareSolverr's browser loaded it.
func getFlareSolverrPage(targetURL string) (string, int, error) {
	if flareSolverrHost == "" {
		return "", 0, fmt.Errorf("FLARESOLVERR_HOST environment variable not set")
	}

	reqBody := FlareSolverrRequest{
		Cmd:        "request.get",
		URL:        targetURL,
		MaxTimeout: 60000,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", 0, err
	}

	resp, err := http.Post(flareSolverrHost+"/v1", "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	var fsResp FlareSolverrResponse
	if err := json.NewDecoder(resp.Body).Decode(&fsResp); err != nil {
		return "", 0, err
	}

	if fsResp.Status != "ok" {
		return "", 0, fmt.Errorf("FlareSolverr error: %s", fsResp.Message)
	}

	return fsResp.Solution.Response, fsResp.Solution.Status, nil
}

// getFlareSolverrCookies retrieves cookies from FlareSolverr for the given URL
func getFlareSolverrCookies(targetURL string) (string, error) {
	if flareSolverrHost == "" {
		return "", fmt.Errorf("FLARESOLVERR_HOST environment variable not set")
	}

	reqBody := FlareSolverrRequest{
		Cmd:        "request.get",
		URL:        targetURL,
		MaxTimeout: 60000,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	resp, err := http.Post(flareSolverrHost+"/v1", "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var fsResp FlareSolverrResponse
	if err := json.NewDecoder(resp.Body).Decode(&fsResp); err != nil {
		return "", err
	}

	if fsResp.Status != "ok" {
		return "", fmt.Errorf("FlareSolverr error: %s", fsResp.Message)
	}

	// Build cookie string from the response
	var cookies []string
	for _, cookie := range fsResp.Solution.Cookies {
		cookies = append(cookies, fmt.Sprintf("%s=%s", cookie.Name, cookie.Value))
	}

	return strings.Join(cookies, "; "), nil
}

func ProxySite(rulesetPath string) fiber.Handler {
	if rulesetPath != "" {
		rs, err := ruleset.NewRuleset(rulesetPath)
		if err != nil {
			panic(err)
		}
		rulesSet = rs
	}

	return func(c *fiber.Ctx) error {
		// Get the url from the URL
		url, err := extractUrl(c)
		if err != nil {
			log.Println("ERROR In URL extraction:", err)
			return c.Status(fiber.StatusBadRequest).SendString(err.Error())
		}

		queries := c.Queries()
		body, _, resp, err := fetchSite(url, queries)
		if err != nil {
			log.Println("ERROR:", err)
			c.SendStatus(fiber.StatusInternalServerError)
			return c.SendString(err.Error())
		}

		c.Cookie(&fiber.Cookie{})
		c.Set("Content-Type", resp.Header.Get("Content-Type"))
		c.Set("Content-Security-Policy", resp.Header.Get("Content-Security-Policy"))

		return c.SendString(body)
	}
}

func modifyURL(uri string, rule ruleset.Rule) (string, error) {
	newUrl, err := url.Parse(uri)
	if err != nil {
		return "", err
	}

	for _, urlMod := range rule.URLMods.Domain {
		re := regexp.MustCompile(urlMod.Match)
		newUrl.Host = re.ReplaceAllString(newUrl.Host, urlMod.Replace)
	}

	for _, urlMod := range rule.URLMods.Path {
		re := regexp.MustCompile(urlMod.Match)
		newUrl.Path = re.ReplaceAllString(newUrl.Path, urlMod.Replace)
	}

	v := newUrl.Query()
	for _, query := range rule.URLMods.Query {
		if query.Value == "" {
			v.Del(query.Key)
			continue
		}
		v.Set(query.Key, query.Value)
	}
	newUrl.RawQuery = v.Encode()

	if rule.GoogleCache {
		newUrl, err = url.Parse("https://webcache.googleusercontent.com/search?q=cache:" + newUrl.String())
		if err != nil {
			return "", err
		}
	}

	return newUrl.String(), nil
}

func fetchSite(urlpath string, queries map[string]string) (string, *http.Request, *http.Response, error) {
	urlQuery := "?"
	if len(queries) > 0 {
		for k, v := range queries {
			urlQuery += k + "=" + v + "&"
		}
	}
	urlQuery = strings.TrimSuffix(urlQuery, "&")
	urlQuery = strings.TrimSuffix(urlQuery, "?")

	u, err := url.Parse(urlpath)
	if err != nil {
		return "", nil, nil, err
	}

	if len(allowedDomains) > 0 && !StringInSlice(u.Host, allowedDomains) {
		return "", nil, nil, fmt.Errorf("domain not allowed. %s not in %s", u.Host, allowedDomains)
	}

	if os.Getenv("LOG_URLS") == "true" {
		log.Println(u.String() + urlQuery)
	}

	// Modify the URI according to ruleset
	rule := fetchRule(u.Host, u.Path)
	url, err := modifyURL(u.String()+urlQuery, rule)
	if err != nil {
		return "", nil, nil, err
	}

	// For pages, return what FlareSolverr's browser loaded. Sites that
	// fingerprint the client reject a refetch even with the solved cookies.
	useFlareSolverr := rule.UseFlareSolverr && flareSolverrHost != "" && !staticAsset.MatchString(u.Path)
	if useFlareSolverr {
		page, status, err := getFlareSolverrPage(url)
		if err == nil {
			req, _ := http.NewRequest("GET", url, nil)
			resp := &http.Response{StatusCode: status, Header: http.Header{}}
			resp.Header.Set("Content-Type", "text/html; charset=utf-8")
			if rule.Headers.CSP != "" {
				resp.Header.Set("Content-Security-Policy", rule.Headers.CSP)
			}
			return rewriteHtml([]byte(page), u, rule), req, resp, nil
		}
		log.Printf("FlareSolverr page failed for %s, fetching directly: %v", url, err)
	}

	// Fetch the site
	client := &http.Client{
		Timeout: time.Second * time.Duration(defaultTimeout),
	}
	req, _ := http.NewRequest("GET", url, nil)

	if rule.Headers.UserAgent != "" {
		req.Header.Set("User-Agent", rule.Headers.UserAgent)
	} else {
		req.Header.Set("User-Agent", UserAgent)
	}

	if rule.Headers.XForwardedFor != "" {
		if rule.Headers.XForwardedFor != "none" {
			req.Header.Set("X-Forwarded-For", rule.Headers.XForwardedFor)
		}
	} else {
		req.Header.Set("X-Forwarded-For", ForwardedFor)
	}

	if rule.Headers.Referer != "" {
		if rule.Headers.Referer != "none" {
			req.Header.Set("Referer", rule.Headers.Referer)
		}
	} else {
		req.Header.Set("Referer", u.String())
	}

	// Handle FlareSolverr integration
	cookieValue := rule.Headers.Cookie
	debug := os.Getenv("LOG_URLS") == "true"

	if useFlareSolverr {
		if fsCookies, err := getFlareSolverrCookies(url); err == nil {
			if cookieValue != "" {
				cookieValue = cookieValue + "; " + fsCookies
			} else {
				cookieValue = fsCookies
			}
			if debug {
				log.Printf("Using FlareSolverr cookies for %s", url)
			}
		} else if debug {
			log.Printf("FlareSolverr error for %s: %v", url, err)
		}
	}

	if cookieValue != "" {
		req.Header.Set("Cookie", cookieValue)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", nil, nil, err
	}
	defer resp.Body.Close()

	bodyB, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, nil, err
	}

	if rule.Headers.CSP != "" {
		// log.Println(rule.Headers.CSP)
		resp.Header.Set("Content-Security-Policy", rule.Headers.CSP)
	} else {
		resp.Header.Del("Content-Security-Policy")
	}

	// log.Print("rule", rule) TODO: Add a debug mode to print the rule
	body := rewriteHtml(bodyB, u, rule)
	return body, req, resp, nil
}

func proxyResourceURL(raw string, baseURL *url.URL) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	target, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if target.Scheme == "" || target.Host == "" {
		target = baseURL.ResolveReference(target)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return raw
	}
	return fmt.Sprintf("%s/%s://%s%s", basePath, target.Scheme, target.Host, target.RequestURI())
}

func rewriteSrcset(srcset string, baseURL *url.URL) string {
	var rewritten strings.Builder
	for i := 0; i < len(srcset); {
		// Preserve whitespace and candidate separators.
		start := i
		for i < len(srcset) && (srcset[i] == ',' || srcset[i] == ' ' || srcset[i] == '\t' || srcset[i] == '\n' || srcset[i] == '\r' || srcset[i] == '\f') {
			i++
		}
		rewritten.WriteString(srcset[start:i])
		if i == len(srcset) {
			break
		}

		// A candidate URL ends at whitespace. Trailing commas delimit a
		// candidate without descriptors and are not part of the URL.
		urlStart := i
		for i < len(srcset) && srcset[i] != ' ' && srcset[i] != '\t' && srcset[i] != '\n' && srcset[i] != '\r' && srcset[i] != '\f' {
			i++
		}
		candidate := srcset[urlStart:i]
		trimmed := strings.TrimRight(candidate, ",")
		rewritten.WriteString(proxyResourceURL(trimmed, baseURL))
		rewritten.WriteString(candidate[len(trimmed):])
		if len(trimmed) != len(candidate) {
			continue
		}

		// Preserve descriptors such as 320w/2x up to the next comma.
		descriptorStart := i
		for i < len(srcset) && srcset[i] != ',' {
			i++
		}
		rewritten.WriteString(srcset[descriptorStart:i])
	}
	return rewritten.String()
}

func rewriteHtml(bodyB []byte, u *url.URL, rule ruleset.Rule) string {
	body := string(bodyB)

	// Rewrite image URLs (including absolute CDN URLs) so image requests stay
	// on Ladder, including when the browser selects a srcset candidate.
	imageURLPattern := regexp.MustCompile(`(?is)(<(?:img|source)\b[^>]*?\s(?:src|data-src)\s*=\s*["'])([^"']*)(["'])`)
	body = imageURLPattern.ReplaceAllStringFunc(body, func(tag string) string {
		parts := imageURLPattern.FindStringSubmatch(tag)
		return parts[1] + proxyResourceURL(parts[2], u) + parts[3]
	})

	srcsetPattern := regexp.MustCompile(`(?is)(<(?:img|source)\b[^>]*?\ssrcset\s*=\s*["'])([^"']*)(["'])`)
	body = srcsetPattern.ReplaceAllStringFunc(body, func(tag string) string {
		parts := srcsetPattern.FindStringSubmatch(tag)
		return parts[1] + rewriteSrcset(parts[2], u) + parts[3]
	})

	// scripts
	scriptPattern := `<script\s+([^>]*\s+)?src="(/)([^"]*)"`
	reScript := regexp.MustCompile(scriptPattern)
	body = reScript.ReplaceAllString(body, fmt.Sprintf(`<script $1 src="%s$3"`, basePath+"/https://"+u.Host+"/"))

	body = strings.ReplaceAll(body, `href="/`, `href="`+basePath+"/https://"+u.Host+"/")
	body = strings.ReplaceAll(body, `url('/`, `url('`+basePath+"/https://"+u.Host+"/")
	body = strings.ReplaceAll(body, `url(/`, `url(`+basePath+"/https://"+u.Host+"/")
	body = strings.ReplaceAll(body, `href="https://`+u.Host, `href="`+basePath+"/https://"+u.Host+"/")
	return body
}

func getenv(key, fallback string) string {
	value := os.Getenv(key)
	if len(value) == 0 {
		return fallback
	}
	return value
}

func fetchRule(domain string, path string) ruleset.Rule {
	if len(rulesSet) == 0 {
		return ruleset.Rule{}
	}
	rule := ruleset.Rule{}
	for _, rule := range rulesSet {
		domains := rule.Domains
		if rule.Domain != "" {
			domains = append(domains, rule.Domain)
		}
		for _, ruleDomain := range domains {
			if ruleDomain == domain || strings.HasSuffix(domain, ruleDomain) {
				if len(rule.Paths) > 0 && !StringInSlice(path, rule.Paths) {
					continue
				}
				// return first match
				return rule
			}
		}
	}
	return rule
}

func applyRules(body string, rule ruleset.Rule) string {
	if len(rulesSet) == 0 {
		return body
	}

	for _, regexRule := range rule.RegexRules {
		re := regexp.MustCompile(regexRule.Match)
		body = re.ReplaceAllString(body, regexRule.Replace)
	}
	for _, injection := range rule.Injections {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			log.Fatal(err)
		}
		if injection.Replace != "" {
			doc.Find(injection.Position).ReplaceWithHtml(injection.Replace)
		}
		if injection.Append != "" {
			doc.Find(injection.Position).AppendHtml(injection.Append)
		}
		if injection.Prepend != "" {
			doc.Find(injection.Position).PrependHtml(injection.Prepend)
		}
		body, err = doc.Html()
		if err != nil {
			log.Fatal(err)
		}
	}

	return body
}

func StringInSlice(s string, list []string) bool {
	for _, x := range list {
		if strings.HasPrefix(s, x) {
			return true
		}
	}
	return false
}
