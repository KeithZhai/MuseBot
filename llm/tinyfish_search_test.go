package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yincongcyincong/MuseBot/conf"
	"github.com/yincongcyincong/MuseBot/utils"
)

// The fixture replaces only the network transport. Production endpoints,
// headers, tool dispatcher and downstream result collection still run.
func mockTinyFish(t *testing.T, search func(http.ResponseWriter, url.Values), fetch func(http.ResponseWriter, map[string]interface{})) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			search(w, r.URL.Query())
			return
		}
		var request map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		fetch(w, request)
	}))
	t.Cleanup(server.Close)
	original := http.DefaultTransport
	destination, _ := url.Parse(server.URL)
	http.DefaultTransport = searchRoundTripper(func(r *http.Request) (*http.Response, error) {
		endpoint := r.URL.Scheme + "://" + r.URL.Host + r.URL.Path
		if !(r.Method == http.MethodGet && endpoint == "https://api.search.tinyfish.ai") &&
			!(r.Method == http.MethodPost && endpoint == "https://api.fetch.tinyfish.ai") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if r.UserAgent() != "MuseBot/TinyFish" || r.Header.Get("X-API-Key") != "tinyfish-test-key" ||
			r.Header.Get("X-TF-Client-Name") != "musebot" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected caller identity or authentication headers")
		}
		copy := r.Clone(r.Context())
		copy.URL.Scheme, copy.URL.Host = destination.Scheme, destination.Host
		return original.RoundTrip(copy)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	previous := conf.ToolsConfInfo.WebSearchProvider
	conf.ToolsConfInfo.WebSearchProvider = "tinyfish"
	t.Cleanup(func() { conf.ToolsConfInfo.WebSearchProvider = previous })
	t.Setenv("TINYFISH_API_KEY", "tinyfish-test-key")
}

func noTinyFishFetch(t *testing.T) func(http.ResponseWriter, map[string]interface{}) {
	return func(http.ResponseWriter, map[string]interface{}) { t.Error("unexpected fetch request") }
}

func noTinyFishSearch(t *testing.T) func(http.ResponseWriter, url.Values) {
	return func(http.ResponseWriter, url.Values) { t.Error("unexpected search request") }
}

const tinyFishResultsFixture = `{"query":"first run","results":[{"position":1,"site_name":"example.com","title":"MCP reference","snippet":"Useful current information","url":"https://example.com/reference"},{"position":2,"title":"","snippet":"","url":"http://example.org/"},{"position":3,"title":"x","url":"javascript:alert(1)"},{"position":4,"title":"again","url":"https://example.com/reference"}],"total_results":4,"page":0}`

func TestTinyFishSearchTaskDispatcher(t *testing.T) {
	mockTinyFish(t, func(w http.ResponseWriter, query url.Values) {
		if query.Get("query") != "first run & more" || len(query) != 1 {
			t.Errorf("request mapping: %v", query)
		}
		_, _ = w.Write([]byte(tinyFishResultsFixture))
	}, noTinyFishFetch(t))
	state, err := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), " first run & more ")
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Results) != 1 || state.Results[0].ID != "search-1" {
		t.Fatalf("missing tool result: %+v", state.Results)
	}
	var result utils.WebSearchResponse
	if err := json.Unmarshal([]byte(state.Results[0].Content), &result); err != nil {
		t.Fatal(err)
	}
	if result.Query != "first run & more" || len(result.Results) != 2 ||
		result.Results[0].URL != "https://example.com/reference" || result.Results[0].Title != "MCP reference" ||
		result.Results[0].Snippet != "Useful current information" || result.Results[1].Title != "http://example.org/" {
		t.Fatalf("unusable downstream result: %+v", result)
	}
}

func TestTinyFishSearchKeepsAtMostEightResults(t *testing.T) {
	mockTinyFish(t, func(w http.ResponseWriter, query url.Values) {
		items := make([]string, 0)
		for i := 0; i < 10; i++ {
			items = append(items, fmt.Sprintf(`{"title":"r%d","snippet":"s","url":"https://example.com/%d"}`, i, i))
		}
		_, _ = w.Write([]byte(`{"results":[` + strings.Join(items, ",") + `]}`))
	}, noTinyFishFetch(t))
	state, _ := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), "many")
	var result utils.WebSearchResponse
	if err := json.Unmarshal([]byte(state.Results[0].Content), &result); err != nil || len(result.Results) != 8 {
		t.Fatalf("results not capped at 8: %v %d", err, len(result.Results))
	}
}

func TestTinyFishSearchErrors(t *testing.T) {
	mockTinyFish(t, func(w http.ResponseWriter, query url.Values) {
		switch query.Get("query") {
		case "invalid key":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"INVALID_API_KEY","message":"Invalid or expired API key"}}`))
		case "no credits":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"code":"INSUFFICIENT_CREDITS"}}`))
		case "rate limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"RATE_LIMIT_EXCEEDED"}}`))
		case "http error":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"SERVICE_UNAVAILABLE","message":"echo tinyfish-test-key"}}`))
		case "malformed":
			_, _ = w.Write([]byte("not JSON"))
		case "no URLs":
			_, _ = w.Write([]byte(`{"results":[{"url":"file:///etc/passwd"}]}`))
		case "large":
			_, _ = w.Write([]byte(strings.Repeat("x", 512*1024+1)))
		case "redirect":
			w.Header().Set("Location", "https://attacker.example/")
			w.WriteHeader(http.StatusFound)
		}
	}, noTinyFishFetch(t))
	expected := map[string]string{
		"invalid key":  "check TINYFISH_API_KEY",
		"no credits":   "HTTP 402",
		"rate limited": "HTTP 429",
		"http error":   "SERVICE_UNAVAILABLE",
		"malformed":    "decode TinyFish search results",
		"no URLs":      "no usable results",
		"large":        "exceeds",
		"redirect":     "HTTP 302",
	}
	for query, detail := range expected {
		state, err := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), query)
		// search failures are fed back to the LLM as the tool result
		if err != nil {
			t.Fatalf("%q returned unexpected error: %v", query, err)
		}
		if len(state.Results) != 1 || !strings.Contains(state.Results[0].Content, "failed") ||
			!strings.Contains(state.Results[0].Content, detail) {
			t.Fatalf("%q did not surface failure as tool result: %+v", query, state.Results)
		}
		if strings.Contains(state.Results[0].Content, "tinyfish-test-key") {
			t.Fatalf("%q leaked the API key into the tool result", query)
		}
	}
}

func TestTinyFishSearchCancellation(t *testing.T) {
	mockTinyFish(t, func(w http.ResponseWriter, query url.Values) {
		time.Sleep(200 * time.Millisecond)
	}, noTinyFishFetch(t))
	for _, timeout := range []time.Duration{0, 30 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		started := time.Now()
		_, err := runSearchTool(ctx, searchTaskAgent(newSearchTask()), "cancel")
		cancel()
		if err == nil || time.Since(started) > time.Second {
			t.Fatalf("cancellation/timeout not propagated: %v", err)
		}
	}
}

func TestTinyFishRejectsMissingKeyAndInvalidInputBeforeNetwork(t *testing.T) {
	previous := conf.ToolsConfInfo.WebSearchProvider
	original := http.DefaultTransport
	t.Cleanup(func() { conf.ToolsConfInfo.WebSearchProvider = previous; http.DefaultTransport = original })
	conf.ToolsConfInfo.WebSearchProvider = "tinyfish"
	http.DefaultTransport = searchRoundTripper(func(r *http.Request) (*http.Response, error) {
		t.Error("rejected call made a network request")
		return nil, fmt.Errorf("unexpected network")
	})
	t.Setenv("TINYFISH_API_KEY", " ")
	state, err := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), "query")
	if err != nil || !strings.Contains(state.Results[0].Content, "TINYFISH_API_KEY is not set") {
		t.Fatalf("missing key was not surfaced as search tool result: %v %+v", err, state)
	}
	state, err = runReadTool(context.Background(), searchTaskAgent(newSearchTask()), "https://example.com/")
	if err != nil || !strings.Contains(state.Results[0].Content, "TINYFISH_API_KEY is not set") {
		t.Fatalf("missing key was not surfaced as read tool result: %v %+v", err, state)
	}
	t.Setenv("TINYFISH_API_KEY", "tinyfish-test-key")
	for _, query := range []string{"", "  ", strings.Repeat("界", 257)} {
		state, err := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), query)
		if err != nil || !strings.Contains(state.Results[0].Content, "failed") {
			t.Fatalf("invalid query %q was not refused: %v %+v", query, err, state.Results)
		}
	}
	for _, pageURL := range []string{
		"", "example.com/page", "ftp://example.com/file", "file:///etc/passwd",
		"http://localhost:8080/", "http://metadata.google.internal/", "http://intranet/", "http://127.0.0.1/",
		"http://10.0.0.5/", "http://169.254.169.254/latest", "http://[::1]/", "https://user:secret@example.com/",
	} {
		state, err := runReadTool(context.Background(), searchTaskAgent(newSearchTask()), pageURL)
		if err != nil || !strings.Contains(state.Results[0].Content, "failed") {
			t.Fatalf("%q was not refused before the request: %v %+v", pageURL, err, state.Results)
		}
	}
}

func TestTinyFishReadTaskDispatcher(t *testing.T) {
	mockTinyFish(t, noTinyFishSearch(t), func(w http.ResponseWriter, request map[string]interface{}) {
		urls, _ := request["urls"].([]interface{})
		if len(urls) != 1 || request["format"] != "markdown" || request["per_url_timeout_ms"] != float64(40000) {
			t.Errorf("request mapping: %v", request)
		}
		switch urls[0] {
		case "https://example.com/article":
			_, _ = w.Write([]byte(`{"results":[{"url":"https://example.com/article","final_url":"https://example.com/article","title":"Example article","text":"# Example article\n\nThe full page text.","format":"markdown"}],"errors":[]}`))
		case "https://example.com/long":
			text, _ := json.Marshal("# Example article\n\n" + strings.Repeat("界", 30000))
			_, _ = w.Write([]byte(`{"results":[{"title":"Long","text":` + string(text) + `}],"errors":[]}`))
		case "https://example.com/untitled":
			_, _ = w.Write([]byte(`{"results":[{"title":null,"text":"Body"}],"errors":[]}`))
		}
	})
	state, err := runReadTool(context.Background(), searchTaskAgent(newSearchTask()), " https://example.com/article ")
	if err != nil {
		t.Fatal(err)
	}
	var page utils.WebReadResponse
	if len(state.Results) != 1 || json.Unmarshal([]byte(state.Results[0].Content), &page) != nil {
		t.Fatalf("missing tool result: %+v", state.Results)
	}
	if page.URL != "https://example.com/article" || page.Title != "Example article" ||
		page.Content != "# Example article\n\nThe full page text." || page.Truncated {
		t.Fatalf("unusable page: %+v", page)
	}
	state, _ = runReadTool(context.Background(), searchTaskAgent(newSearchTask()), "https://example.com/long")
	if err := json.Unmarshal([]byte(state.Results[0].Content), &page); err != nil ||
		!page.Truncated || len([]rune(page.Content)) != 20000 || !strings.HasPrefix(page.Content, "# Example article") {
		t.Fatalf("long page was not capped: %v %d runes, truncated %v", err, len([]rune(page.Content)), page.Truncated)
	}
	state, _ = runReadTool(context.Background(), searchTaskAgent(newSearchTask()), "https://example.com/untitled")
	if err := json.Unmarshal([]byte(state.Results[0].Content), &page); err != nil || page.Title != "https://example.com/untitled" {
		t.Fatalf("untitled page: %v %+v", err, page)
	}
}

func TestTinyFishReadErrors(t *testing.T) {
	mockTinyFish(t, noTinyFishSearch(t), func(w http.ResponseWriter, request map[string]interface{}) {
		urls, _ := request["urls"].([]interface{})
		switch urls[0] {
		case "https://example.com/missing":
			_, _ = w.Write([]byte(`{"results":[],"errors":[{"url":"https://example.com/missing","error":"page_not_found","status":404}],"request_id":"r"}`))
		case "https://example.com/blocked":
			_, _ = w.Write([]byte(`{"results":[],"errors":[{"url":"https://example.com/blocked","error":"bot_blocked"}]}`))
		case "https://example.com/empty":
			_, _ = w.Write([]byte(`{"results":[{"title":"Empty","text":"  "}],"errors":[]}`))
		case "https://example.com/json-tree":
			_, _ = w.Write([]byte(`{"results":[{"title":"Tree","text":{"type":"document"}}],"errors":[]}`))
		case "https://example.com/malformed":
			_, _ = w.Write([]byte("not JSON"))
		case "https://example.com/invalid-key":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"INVALID_API_KEY"}}`))
		case "https://example.com/large":
			_, _ = w.Write([]byte(strings.Repeat("x", 4*1024*1024+1)))
		}
	})
	expected := map[string]string{
		"https://example.com/missing":     "page_not_found (HTTP 404)",
		"https://example.com/blocked":     "bot_blocked",
		"https://example.com/empty":       "no page text",
		"https://example.com/json-tree":   "no page text",
		"https://example.com/malformed":   "decode TinyFish fetch result",
		"https://example.com/invalid-key": "check TINYFISH_API_KEY",
		"https://example.com/large":       "exceeds",
	}
	for pageURL, detail := range expected {
		state, err := runReadTool(context.Background(), searchTaskAgent(newSearchTask()), pageURL)
		// a failed read is fed back to the model, which still has the snippets
		if err != nil {
			t.Fatalf("%q returned unexpected error: %v", pageURL, err)
		}
		if len(state.Results) != 1 || !strings.Contains(state.Results[0].Content, "failed") ||
			!strings.Contains(state.Results[0].Content, detail) {
			t.Fatalf("%q did not surface failure as tool result: %+v", pageURL, state.Results)
		}
		if strings.Contains(state.Results[0].Content, "tinyfish-test-key") {
			t.Fatalf("%q leaked the API key into the tool result", pageURL)
		}
	}
}

func TestWebSearchAgentGetsWebReadWithTinyFish(t *testing.T) {
	previous := conf.ToolsConfInfo.WebSearchProvider
	t.Cleanup(func() { conf.ToolsConfInfo.WebSearchProvider = previous })
	conf.ToolsConfInfo.WebSearchProvider = "tinyfish"
	conf.RegisterBuiltinTools()
	value, _ := conf.TaskTools.Load(conf.BuiltinWebSearchTool)
	names := make([]string, 0)
	for _, tool := range newSearchTask().newTaskLLM("research", value.(*conf.AgentInfo), false).OpenAITools {
		names = append(names, tool.Function.Name)
	}
	if len(names) != 2 || names[1] != conf.BuiltinWebReadTool {
		t.Fatalf("tinyfish search agent tools = %v", names)
	}
}

func TestTinyFishLive(t *testing.T) {
	if os.Getenv("MUSEBOT_TINYFISH_LIVE_TEST") != "1" || os.Getenv("TINYFISH_API_KEY") == "" {
		t.Skip("set MUSEBOT_TINYFISH_LIVE_TEST=1 and TINYFISH_API_KEY for live validation")
	}
	previous := conf.ToolsConfInfo.WebSearchProvider
	conf.ToolsConfInfo.WebSearchProvider = "tinyfish"
	t.Cleanup(func() { conf.ToolsConfInfo.WebSearchProvider = previous })
	state, err := runSearchTool(context.Background(), searchTaskAgent(newSearchTask()), "Go programming language documentation")
	if err != nil {
		t.Fatal(err)
	}
	var result utils.WebSearchResponse
	if err := json.Unmarshal([]byte(state.Results[0].Content), &result); err != nil || len(result.Results) == 0 {
		t.Fatalf("live search returned no results: %v %s", err, state.Results[0].Content)
	}
	t.Logf("search: %d results, first %s", len(result.Results), result.Results[0].URL)
	state, err = runReadTool(context.Background(), searchTaskAgent(newSearchTask()), "https://go.dev/doc/")
	if err != nil {
		t.Fatal(err)
	}
	var page utils.WebReadResponse
	if err := json.Unmarshal([]byte(state.Results[0].Content), &page); err != nil || page.Content == "" {
		t.Fatalf("live read returned no page text: %v %s", err, state.Results[0].Content)
	}
	t.Logf("read: %s, %d runes, truncated %v", page.Title, len([]rune(page.Content)), page.Truncated)
}
