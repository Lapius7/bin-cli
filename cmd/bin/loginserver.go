package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"
)

const (
	accountURL = "https://account.lapius7.com"
	// Lapount に登録された、この CLI の client_id(公開クライアント。秘密情報ではない)。
	lapountClientID = "lp_WxjTLN60r2YdI-YnR-3JN-Zr"
	// ブラウザでの操作を待つ時間(認可コード自体の有効期限は60秒)。
	loginTimeout = 5 * time.Minute
)

type callbackResult struct {
	Code  string
	Error string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func resultPage(msg string) string {
	return `<!doctype html><html lang="` + lang + `"><head><meta charset="utf-8"><title>` + html.EscapeString(T("bin ログイン")) + `</title>
<style>body{font-family:system-ui,sans-serif;display:flex;align-items:center;justify-content:center;height:100vh;margin:0;background:#0f172a;color:#e2e8f0}
.box{text-align:center}h1{font-size:1.25rem}</style></head>
<body><div class="box"><h1>` + html.EscapeString(msg) + `</h1></div></body></html>`
}

// loginViaBrowser は Lapount(account.lapius7.com)の標準の認可コード+PKCE(S256)でログインする
// (RFC 8252: ループバックのリダイレクト)。トークンは URL に載らず、認可コードを PKCE の検証つきで
// 交換して受け取る。state でブラウザからの戻りを確かめる。
func loginViaBrowser(cfg Config) (*Session, error) {
	verifier, err := randomURLSafe(48)
	if err != nil {
		return nil, err
	}
	state, err := randomURLSafe(24)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	resultCh := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(resultPage(T("ログインに失敗しました。このタブを閉じてCLIを確認してください。"))))
			return
		}
		res := callbackResult{Code: q.Get("code"), Error: q.Get("error")}
		if res.Code == "" && res.Error == "" {
			res.Error = "no_code"
		}
		select {
		case resultCh <- res:
		default:
		}
		if res.Error != "" {
			_, _ = w.Write([]byte(resultPage(T("ログインに失敗しました。このタブを閉じてCLIを確認してください。"))))
			return
		}
		_, _ = w.Write([]byte(resultPage(T("ログインが完了しました。このタブを閉じてください。"))))
	})

	// ポート0でOSに空いているポートを選ばせる(固定ポートの乗っ取り対策)。ホストは127.0.0.1のみ。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf(T("ローカルサーバーの起動に失敗しました: %w"), err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)
	authURL := strings.TrimRight(accountURL, "/") + "/oauth2/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {lapountClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"lapount_session"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}.Encode()

	fmt.Printf(T("%s 以下のURLをクリック(または手動でコピーしてブラウザに貼り付け)して開いてください:\n"), cyan("→"))
	fmt.Printf("  %s\n", authURL)

	select {
	case res := <-resultCh:
		if res.Error != "" || res.Code == "" {
			return nil, fmt.Errorf(T("ログインに失敗しました(認可コードを受信できませんでした: %s)"), res.Error)
		}
		tok, err := exchangeCode(res.Code, verifier, redirectURI)
		if err != nil {
			return nil, err
		}
		email := fetchEmail(cfg, tok.AccessToken)
		session := Session{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Email: email}
		if err := saveSession(session); err != nil {
			return nil, err
		}
		return &session, nil
	case <-time.After(loginTimeout):
		return nil, fmt.Errorf(T("タイムアウトしました(%s以内にブラウザでのログインが完了しませんでした。もう一度 `bin login` からやり直してください)"), loginTimeout)
	}
}

// exchangeCode は認可コードと code_verifier を /oauth2/token に送り、セッションを受け取る。
func exchangeCode(code, verifier, redirectURI string) (*tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {lapountClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(accountURL, "/")+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// セッション一覧に「どのCLIか」が分かる値で載せる
	ver := version
	if ver == "" {
		ver = "dev"
	}
	req.Header.Set("User-Agent", fmt.Sprintf("bin-cli/%s (%s/%s)", ver, runtime.GOOS, runtime.GOARCH))
	client := &http.Client{Timeout: 30 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return nil, wrapNetworkError(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out tokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf(T("レスポンスの解析に失敗しました: %s"), string(body))
	}
	if res.StatusCode >= 300 || out.AccessToken == "" || out.RefreshToken == "" {
		return nil, fmt.Errorf(T("ログインに失敗しました: %s %s"), out.Error, out.Description)
	}
	return &out, nil
}
