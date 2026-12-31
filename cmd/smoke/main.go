// Command smoke exercises the platform flow against a running freetoken
// instance: it registers a throwaway account on the console API, mints a
// platform token, lists the models exposed by the upstream API key pool, then
// sends one streaming chat completion per provider plus one "auto" request to
// verify routing and fallback.
//
// The upstream keys are supplied by the platform administrator (channel
// management -> upstream API keys); the smoke account never holds any upstream
// credential.
//
// Usage:
//
//	go run ./cmd/smoke -console http://127.0.0.1:8081 -api http://127.0.0.1:8080
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"time"
)

// providerOrder is the order in which the per-provider checks are reported.
var providerOrder = []string{"groq", "cerebras", "openrouter"}

type streamResult struct {
	provider     string
	requested    string
	status       int
	chosen       string
	chosenModel  string
	fallback     string
	requestID    string
	chunks       int
	reply        string
	firstToken   time.Duration
	total        time.Duration
	errMsg       string
	responseBody string
}

func main() {
	consoleURL := flag.String("console", "http://127.0.0.1:8081", "console base URL")
	apiURL := flag.String("api", "http://127.0.0.1:8080", "public data-plane base URL")
	email := flag.String("email", "", "console account email (default: unique smoke address)")
	password := flag.String("password", "", "console account password (default: generated)")
	flag.Parse()

	*consoleURL = strings.TrimRight(*consoleURL, "/")
	*apiURL = strings.TrimRight(*apiURL, "/")

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	run := time.Now().Unix()
	em := *email
	if em == "" {
		em = fmt.Sprintf("smoke%d@example.com", run)
	}
	pw := *password
	if pw == "" {
		pw = fmt.Sprintf("Smoke-%d-Key!pass", run)
	}

	if err := registerOrLogin(client, *consoleURL, em, pw); err != nil {
		fatalf("console auth: %v", err)
	}
	fmt.Printf("console account: %s / %s\n", em, pw)

	token, err := createToken(client, *consoleURL, "smoke")
	if err != nil {
		fatalf("create API key: %v", err)
	}
	fmt.Printf("API key %s...\n\n", token[:11])

	modelsByProvider, err := listModels(client, *apiURL, token)
	if err != nil {
		fatalf("list models: %v", err)
	}
	if len(modelsByProvider) == 0 {
		fatalf("the platform pool exposes no models; ask an administrator to add a upstream API key to a channel first")
	}

	providers := orderedProviders(modelsByProvider)
	var results []streamResult
	for _, provider := range providers {
		model := modelsByProvider[provider]
		res := streamChat(client, *apiURL, token, model)
		res.provider = provider
		results = append(results, res)
	}

	auto := streamChat(client, *apiURL, token, "auto")
	auto.provider = "auto"
	results = append(results, auto)

	fmt.Println()
	printResults(results)

	failed := 0
	for _, r := range results {
		if r.errMsg != "" || r.status != http.StatusOK || r.chunks == 0 {
			failed++
		}
	}
	if failed > 0 {
		fmt.Printf("\n%d/%d checks failed\n", failed, len(results))
		os.Exit(1)
	}
	fmt.Printf("\nall %d streaming checks passed\n", len(results))
}

func orderedProviders(byProvider map[string]string) []string {
	seen := make(map[string]bool, len(byProvider))
	out := make([]string, 0, len(byProvider))
	for _, p := range providerOrder {
		if _, ok := byProvider[p]; ok {
			out = append(out, p)
			seen[p] = true
		}
	}
	rest := make([]string, 0, len(byProvider))
	for p := range byProvider {
		if !seen[p] {
			rest = append(rest, p)
		}
	}
	// Deterministic order for any additional providers.
	for i := 0; i < len(rest); i++ {
		for j := i + 1; j < len(rest); j++ {
			if rest[j] < rest[i] {
				rest[i], rest[j] = rest[j], rest[i]
			}
		}
	}
	return append(out, rest...)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "smoke: "+format+"\n", args...)
	os.Exit(1)
}

// ------------------------------------------------------------ console calls

func registerOrLogin(client *http.Client, consoleURL, email, password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	status, body, err := consoleJSON(ctx, client, http.MethodPost, consoleURL+"/api/auth/register", map[string]string{
		"email":        email,
		"password":     password,
		"display_name": "smoke test",
	})
	if err != nil {
		return err
	}
	if status == http.StatusCreated {
		return nil
	}
	if status == http.StatusConflict {
		status, body, err = consoleJSON(ctx, client, http.MethodPost, consoleURL+"/api/auth/login", map[string]string{
			"email":    email,
			"password": password,
		})
		if err != nil {
			return err
		}
		if status == http.StatusOK {
			return nil
		}
	}
	return fmt.Errorf("status %d: %s", status, apiErrorMessage(body))
}

func createToken(client *http.Client, consoleURL, name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, body, err := consoleJSON(ctx, client, http.MethodPost, consoleURL+"/api/tokens", map[string]string{"name": name})
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("status %d: %s", status, apiErrorMessage(body))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("unexpected token response: %s", truncate(string(body), 200))
	}
	return out.Token, nil
}

func consoleJSON(ctx context.Context, client *http.Client, method, url string, payload any) (int, []byte, error) {
	var rdr io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Requested-With", "freetoken")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, nil
}

// ------------------------------------------------------------ data-plane calls

// listModels returns one model id per provider from GET /v1/models. Only
// providers backed by the upstream API key pool are listed by the server.
func listModels(client *http.Client, apiURL, token string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, apiErrorMessage(body))
	}
	var out struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	pick := map[string]string{}
	for _, m := range out.Data {
		// Prefer the provider's highest-priority (lowest cost) model: /v1/models
		// is already ordered by priority, and an explicit provider/model pins
		// routing instead of falling back through "auto".
		if _, ok := pick[m.OwnedBy]; !ok {
			pick[m.OwnedBy] = m.ID
		}
	}
	return pick, nil
}

func streamChat(client *http.Client, apiURL, token, model string) streamResult {
	res := streamResult{requested: model}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	payload := map[string]any{
		"model":      model,
		"stream":     true,
		"max_tokens": 32,
		"messages": []map[string]string{
			{"role": "user", "content": "Reply with the single word: pong"},
		},
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		res.errMsg = err.Error()
		return res
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		res.errMsg = err.Error()
		return res
	}
	defer resp.Body.Close()

	res.status = resp.StatusCode
	res.chosen = resp.Header.Get("X-Provider")
	res.chosenModel = resp.Header.Get("X-Model")
	res.fallback = resp.Header.Get("X-Fallback-Count")
	res.requestID = resp.Header.Get("X-Request-Id")

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		res.responseBody = truncate(string(body), 300)
		res.errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		res.total = time.Since(start)
		return res
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var text strings.Builder
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		if res.chunks == 0 && res.firstToken == 0 {
			res.firstToken = time.Since(start)
		}
		res.chunks++
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err == nil && len(chunk.Choices) > 0 {
			text.WriteString(chunk.Choices[0].Delta.Content)
		}
	}
	res.total = time.Since(start)
	if err := sc.Err(); err != nil && res.errMsg == "" {
		res.errMsg = "stream read: " + err.Error()
	}
	res.reply = strings.TrimSpace(text.String())
	if res.reply == "" && res.chunks > 0 {
		res.reply = "(no text delta)"
	}
	return res
}

// ------------------------------------------------------------ output

func printResults(results []streamResult) {
	fmt.Printf("%-10s %-14s %-8s %-9s %-8s %-7s %-7s %s\n", "PROVIDER", "CHOSEN", "HTTP", "FALLBACK", "CHUNKS", "1ST", "TOTAL", "REPLY / ERROR")
	for _, r := range results {
		chosen := r.chosen
		if chosen == "" {
			chosen = "-"
		}
		fb := r.fallback
		if fb == "" {
			fb = "-"
		}
		first := "-"
		if r.firstToken > 0 {
			first = r.firstToken.Round(time.Millisecond).String()
		}
		detail := r.reply
		if detail == "" && r.responseBody != "" {
			detail = r.responseBody
		}
		if r.errMsg != "" {
			detail = strings.TrimSpace(r.errMsg + " " + detail)
		}
		fmt.Printf("%-10s %-14s %-8d %-9s %-8d %-7s %-7s %s\n",
			r.provider, chosen, r.status, fb, r.chunks, first, r.total.Round(time.Millisecond).String(), truncate(oneLine(detail), 60))
	}
	fmt.Println()
	for _, r := range results {
		if r.requested != "" && r.requested != "auto" {
			fmt.Printf("  %-10s model=%s chosen_model=%s request_id=%s\n", r.provider, r.requested, r.chosenModel, r.requestID)
		} else if r.provider == "auto" {
			fmt.Printf("  %-10s model=auto chosen=%s chosen_model=%s fallback=%s request_id=%s\n", r.provider, r.chosen, r.chosenModel, r.fallback, r.requestID)
		}
	}
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func apiErrorMessage(body []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Error.Message != "" {
		return env.Error.Code + ": " + env.Error.Message
	}
	return truncate(strings.TrimSpace(string(body)), 200)
}
