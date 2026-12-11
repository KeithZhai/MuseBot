package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	tinyFishSearchURL    = "https://api.search.tinyfish.ai"
	tinyFishFetchURL     = "https://api.fetch.tinyfish.ai"
	tinyFishUserAgent    = "MuseBot/TinyFish"
	tinyFishClientName   = "musebot" // X-TF-Client-Name, so TinyFish can attribute the traffic
	tinyFishReadMaxBytes = 4 * 1024 * 1024
)

// TinyFishWebSearch calls TinyFish Search with the key from TINYFISH_API_KEY.
// It keeps the built-in web_search response contract, so task models receive
// source URLs and snippets.
func TinyFishWebSearch(ctx context.Context, query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", fmt.Errorf("query is required")
	}
	if utf8.RuneCountInString(query) > webSearchMaxQueryRunes {
		return "", fmt.Errorf("query exceeds %d characters", webSearchMaxQueryRunes)
	}
	apiKey, err := tinyFishAPIKey()
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, webSearchTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		tinyFishSearchURL+"?"+url.Values{"query": {query}}.Encode(), nil)
	if err != nil {
		return "", err
	}
	content, err := doTinyFishRequest(request, apiKey, webSearchMaxBytes, "search")
	if err != nil {
		return "", err
	}
	return parseTinyFishSearch(query, content)
}

// TinyFishReadPage reads one public page as markdown through TinyFish Fetch,
// so a task can read the full text behind a search result instead of its
// snippet. Local and private hosts are refused before the request is sent, and
// TinyFish Fetch refuses them again on its side. If the page cannot be read,
// the error is returned to the task, which still has the search snippets.
func TinyFishReadPage(ctx context.Context, pageURL string) (string, error) {
	pageURL = strings.TrimSpace(pageURL)
	if err := checkWebReadURL(pageURL); err != nil {
		return "", err
	}
	apiKey, err := tinyFishAPIKey()
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, webSearchTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]interface{}{
		"urls":   []string{pageURL},
		"format": "markdown",
		// leave time for the API to answer with a per-URL timeout error
		"per_url_timeout_ms": (webSearchTimeout - 5*time.Second).Milliseconds(),
	})
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tinyFishFetchURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	content, err := doTinyFishRequest(request, apiKey, tinyFishReadMaxBytes, "fetch")
	if err != nil {
		return "", err
	}
	return parseTinyFishFetch(pageURL, content)
}

func tinyFishAPIKey() (string, error) {
	apiKey := strings.TrimSpace(os.Getenv("TINYFISH_API_KEY"))
	if apiKey == "" {
		return "", fmt.Errorf("TINYFISH_API_KEY is not set")
	}
	return apiKey, nil
}

func doTinyFishRequest(request *http.Request, apiKey string, limit int, method string) ([]byte, error) {
	request.Header.Set("X-API-Key", apiKey)
	request.Header.Set("X-TF-Client-Name", tinyFishClientName)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", tinyFishUserAgent)

	httpClient := &http.Client{
		Timeout: webSearchTimeout,
		// the API answers directly; never send the key on to another host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	content, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(content) > limit {
		return nil, fmt.Errorf("TinyFish %s response exceeds %d bytes", method, limit)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, tinyFishError(method, response.StatusCode, content)
	}
	return content, nil
}

// tinyFishError names the common failures (401 invalid key, 402 no credits,
// 429 rate limited or daily allowance used) and keeps the API's own error code
// for the rest. The response body is not echoed back to the task.
func tinyFishError(method string, status int, content []byte) error {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(content, &body)
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("TinyFish %s returned HTTP %d: check TINYFISH_API_KEY", method, status)
	case http.StatusPaymentRequired:
		return fmt.Errorf("TinyFish %s returned HTTP %d: no credits left on the account", method, status)
	case http.StatusTooManyRequests:
		return fmt.Errorf("TinyFish %s returned HTTP %d: rate limited or daily allowance used", method, status)
	}
	if code := strings.TrimSpace(body.Error.Code); code != "" && len(code) <= 64 {
		return fmt.Errorf("TinyFish %s returned HTTP %d: %s", method, status, code)
	}
	return fmt.Errorf("TinyFish %s returned HTTP %d", method, status)
}

func parseTinyFishSearch(query string, content []byte) (string, error) {
	var response struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		} `json:"results"`
	}
	if err := json.Unmarshal(content, &response); err != nil {
		return "", fmt.Errorf("decode TinyFish search results: %w", err)
	}
	output := WebSearchResponse{Query: query, Results: make([]WebSearchResult, 0)}
	seen := make(map[string]bool)
	for _, item := range response.Results {
		parsed, err := url.Parse(item.URL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || seen[item.URL] {
			continue
		}
		seen[item.URL] = true
		title := strings.TrimSpace(item.Title)
		if title == "" {
			title = item.URL
		}
		output.Results = append(output.Results, WebSearchResult{Title: title, URL: item.URL, Snippet: strings.TrimSpace(item.Snippet)})
		if len(output.Results) == webSearchMaxResults {
			break
		}
	}
	if len(output.Results) == 0 {
		return "", fmt.Errorf("TinyFish web search returned no usable results")
	}
	encoded, err := json.Marshal(output)
	return string(encoded), err
}

// parseTinyFishFetch reads the Fetch response. A page that could not be read
// comes back in errors[] with HTTP 200, so that case is an error too.
func parseTinyFishFetch(pageURL string, content []byte) (string, error) {
	var response struct {
		Results []struct {
			Title *string         `json:"title"`
			Text  json.RawMessage `json:"text"`
		} `json:"results"`
		Errors []struct {
			Error  string `json:"error"`
			Status int    `json:"status"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(content, &response); err != nil {
		return "", fmt.Errorf("decode TinyFish fetch result: %w", err)
	}
	for _, result := range response.Results {
		var text string
		if json.Unmarshal(result.Text, &text) != nil || strings.TrimSpace(text) == "" {
			continue
		}
		output := WebReadResponse{URL: pageURL, Title: pageURL, Content: strings.TrimSpace(text)}
		if result.Title != nil && strings.TrimSpace(*result.Title) != "" {
			output.Title = strings.TrimSpace(*result.Title)
		}
		if runes := []rune(output.Content); len(runes) > webRouterReadMaxRunes {
			output.Content = string(runes[:webRouterReadMaxRunes])
			output.Truncated = true
		}
		encoded, err := json.Marshal(output)
		return string(encoded), err
	}
	for _, failure := range response.Errors {
		if failure.Error == "" {
			continue
		}
		if failure.Status != 0 {
			return "", fmt.Errorf("TinyFish fetch failed: %s (HTTP %d)", failure.Error, failure.Status)
		}
		return "", fmt.Errorf("TinyFish fetch failed: %s", failure.Error)
	}
	return "", fmt.Errorf("TinyFish fetch returned no page text")
}
