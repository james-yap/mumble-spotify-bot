package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const callback = "127.0.0.1:8898"

type account struct {
	ClientID string
	Token    *oauth2.Token
}

func spotify(id string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:    id,
		RedirectURL: "http://" + callback + "/callback",
		Scopes:      []string{"user-read-playback-state"},
		Endpoint: oauth2.Endpoint{
			AuthURL:   "https://accounts.spotify.com/authorize",
			TokenURL:  "https://accounts.spotify.com/api/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}
}

func login(ctx context.Context, id string) error {
	listener, err := net.Listen("tcp4", callback)
	if err != nil {
		return err
	}
	cfg := spotify(id)
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	codes := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		q := r.URL.Query()
		if r.Host != callback || q.Get("state") != state {
			http.Error(w, "Unexpected login request.", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "Return to the SSH terminal to check the result. You can close this tab.")
		select {
		case codes <- q.Get("code"):
		default:
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	fmt.Printf("Open this link in a browser with SSH forwarding -L %s:%s\n%s\n", callback, callback,
		cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)))
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Minute):
		return errors.New("login timed out")
	case code := <-codes:
		if code == "" {
			return errors.New("Spotify authorization declined")
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
		if err != nil {
			return errors.New("Spotify token exchange failed; check the client ID and redirect URI")
		}
		if err := locked(func() error { return save("account.json", account{id, token}) }); err != nil {
			return err
		}
		fmt.Println("Linked Spotify (read-only).")
		return nil
	}
}

// Only the daemon refreshes tokens. Serialize refresh and logout to avoid
// restoring a removed account when a refresh finishes during logout.
func accessToken(ctx context.Context) (string, error) {
	var access string
	err := locked(func() error {
		var a account
		if err := load("account.json", &a); err != nil {
			return err
		}
		if a.Token == nil {
			return errors.New("missing Spotify token")
		}
		if !a.Token.Valid() {
			token, err := spotify(a.ClientID).TokenSource(ctx, a.Token).Token()
			if err != nil {
				return errors.New("Spotify refresh failed; run login again")
			}
			a.Token = token
			if err := save("account.json", a); err != nil {
				return err
			}
		}
		access = a.Token.AccessToken
		return nil
	})
	return access, err
}

type track struct {
	Name     string                   `json:"name"`
	Artists  []struct{ Name string }  `json:"artists"`
	External struct{ Spotify string } `json:"external_urls"`
}

func (t track) label() string {
	name := t.Name
	if len(t.Artists) > 0 {
		name += " — " + t.Artists[0].Name
	}
	label := html.EscapeString(fmt.Sprintf("%.110s", name))
	if strings.HasPrefix(t.External.Spotify, "https://open.spotify.com/") {
		return `<a href="` + html.EscapeString(t.External.Spotify) + `">` + label + `</a>`
	}
	return label
}

func playback(ctx context.Context, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	token, err := accessToken(ctx)
	if err != nil {
		return "", err
	}
	endpoint := "https://api.spotify.com/v1/me/player"
	if command == "!queue" {
		endpoint += "/queue"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 204:
		return "No active Spotify player.", nil
	case 200:
	default:
		return "", fmt.Errorf("Spotify API returned %s", res.Status)
	}
	var p struct {
		Item    *track  `json:"item"`
		Playing bool    `json:"is_playing"`
		Queue   []track `json:"queue"`
	}
	if err := json.NewDecoder(res.Body).Decode(&p); err != nil {
		return "", err
	}
	if command == "!np" {
		if p.Item == nil || !p.Playing {
			return "Nothing playing on Spotify.", nil
		}
		return "Spotify: " + p.Item.label(), nil
	}
	if len(p.Queue) == 0 {
		return "Spotify queue is empty.", nil
	}
	lines := []string{"Up next on Spotify:"}
	for i, song := range p.Queue[:min(5, len(p.Queue))] {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, song.label()))
	}
	return strings.Join(lines, "<br>"), nil
}
