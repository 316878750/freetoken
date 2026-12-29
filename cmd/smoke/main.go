// Command smoke exercises the full BYOK flow against a running freetoken
// instance and the real Groq / Cerebras / OpenRouter APIs.
//
// It registers a throwaway account on the console API, stores whichever
// provider keys are present in GROQ_API_KEY, CEREBRAS_API_KEY and
// OPENROUTER_API_KEY, mints a platform token, then sends one streaming chat
// completion per provider plus one "auto" request to verify fallback routing.
//
// Usage:
//
//	GROQ_API_KEY=... CEREBRAS_API_KEY=... OPENROUTER_API_KEY=... go run ./cmd/smoke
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

type providerKey struct {
	id  string
	env string
}

var providerKeys = []providerKey{
	{"groq", "GROQ_API_KEY"},
	{"cerebras", "CEREBRAS_API_KEY"},
	{"openrouter", "OPENROUTER_API_KEY"},
}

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

	keys := map[string]string{}
	for _, pk := range providerKeys {
		if v := strings.TrimSpace(os.Getenv(pk.env)); v != "" {
			keys[pk.id] = v
		}
	}
	if len(keys) == 0 {
		fmt.Fprintln(os.Stderr, "smoke: no provider keys found; set at least one of GROQ_API_KEY, CEREBRAS_API_KEY, OPENROUTER_API_KEY")
		os.Exit(2)
	}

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

	for _, pk := range providerKeys {
		key, ok := keys[pk.id]
		if !ok {
			fmt.Printf("skip  %-10s (%s not set)\n", pk.id, pk.env)
			continue
		}
		if err := addCredential(client, *consoleURL, pk.id, key); err != nil {
			fatalf("add %s credential: %v", pk.id, err)
		}
		fmt.Printf("key   %-10s stored (encrypted)\n", pk.id)
	}

	token, err := createToken(client, *consoleURL, "smoke")
	if err != nil {
		fatalf("create platform token: %v", err)
	}
	fmt.Printf("token %s...\n\n", token[:11])

	modelsByProvider, err := listModels(client, *apiURL, token)
	if err != nil {
		fatalf("list models: %v", err)
	}

	var results []streamResult
	for _, pk := range providerKeys {
		if _, ok := keys[pk.id]; !ok {
			continue
		}
		model := modelsByProvider[pk.id]
		if model == "" {
			results = append(results, streamResult{provider: pk.id, requested: "(none)", errMsg: "no model exposed for provider"})
			continue
		}
		res := streamChat(client, *apiURL, token, model)
		res.provider = pk.id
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

func addCredential(client *http.Client, consoleURL, providerID, apiKey string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, body, err := consoleJSON(ctx, client, http.MethodPost, consoleURL+"/api/credentials", map[string]string{
		"provider_id": providerID,
		"api_key":     apiKey,
		"label":       "smoke",
	})
	if err != nil {
		return err
	}
	if status == http.StatusCreated || status == http.StatusOK {
		return nil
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
