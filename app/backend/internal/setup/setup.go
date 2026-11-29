// Package setup implements the `veilpost-api setup-token` command: it issues
// first-run setup tokens and, with Wait, keeps issuing a new one whenever the
// current one expires until an administrator exists.
package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/wheakerd/veilpost/app/backend/internal/auth"
)

// Options controls one run. Origin is the console address the link points
// to; without it the link is printed as a path.
type Options struct {
	Wait   bool
	JSON   bool
	Origin string
	// Poll is how often Wait checks for an administrator; zero means one second.
	Poll time.Duration
	// Now is the clock that decides when a token has expired; nil means time.Now.
	Now func() time.Time
}

// Event is one line of JSON output.
type Event struct {
	Event     string `json:"event"`
	Token     string `json:"token,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Run issues a token and prints its link. With Wait it returns when an
// administrator exists, or with the context's error when cancelled.
func Run(ctx context.Context, service *auth.Service, out io.Writer, options Options) error {
	if options.Poll <= 0 {
		options.Poll = time.Second
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	token, err := service.IssueSetupToken(ctx)
	if errors.Is(err, auth.ErrSetupComplete) {
		return complete(out, options, false)
	}
	if err != nil {
		return err
	}
	if err := printToken(out, options, token, false); err != nil || !options.Wait {
		return err
	}
	ticker := time.NewTicker(options.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if !options.JSON {
				fmt.Fprintf(out, "\nStopped waiting. The last link stays valid until %s; run setup-token again for a new one.\n", clock(token.ExpiresAt))
			}
			return ctx.Err()
		case <-ticker.C:
		}
		done, err := service.SetupComplete(ctx)
		if ctx.Err() != nil {
			continue
		}
		if err != nil {
			return err
		}
		if done {
			return complete(out, options, true)
		}
		if options.Now().Before(token.ExpiresAt) {
			continue
		}
		token, err = service.IssueSetupToken(ctx)
		if errors.Is(err, auth.ErrSetupComplete) {
			return complete(out, options, true)
		}
		if err != nil {
			return err
		}
		if err := printToken(out, options, token, true); err != nil {
			return err
		}
	}
}

// Link is the setup page address carrying token in its fragment, which
// browsers never send to the server.
func Link(origin, token string) string {
	return origin + "/setup#token=" + token
}

func printToken(out io.Writer, options Options, token auth.SetupToken, renewed bool) error {
	link := Link(options.Origin, token.Token)
	if options.JSON {
		event := Event{Event: "token", Token: token.Token, ExpiresAt: token.ExpiresAt.UTC().Format(time.RFC3339Nano)}
		if options.Origin != "" {
			event.URL = link
		}
		return writeEvent(out, event)
	}
	if renewed {
		fmt.Fprintln(out, "\nThe previous link expired.")
	}
	where := "Open this link"
	if options.Origin == "" {
		where = "Open this path on the console address"
	}
	_, err := fmt.Fprintf(out, "%s to create the first administrator (single use, valid until %s):\n  %s\n", where, clock(token.ExpiresAt), link)
	if err == nil && options.Wait {
		_, err = fmt.Fprintln(out, "Waiting for the administrator to be created; a new link is printed when this one expires. Press Ctrl+C to stop.")
	}
	return err
}

func complete(out io.Writer, options Options, created bool) error {
	if options.JSON {
		return writeEvent(out, Event{Event: "complete"})
	}
	if !created {
		_, err := fmt.Fprintln(out, "Setup is complete: an administrator account already exists. No setup token was issued.")
		return err
	}
	signIn := "the console"
	if options.Origin != "" {
		signIn = options.Origin + "/login"
	}
	_, err := fmt.Fprintf(out, "\nThe administrator was created, and setup tokens are no longer valid.\nNext steps:\n  1. Sign in at %s.\n  2. Turn on two-step verification under Account security.\n", signIn)
	return err
}

func writeEvent(out io.Writer, event Event) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", data)
	return err
}

func clock(at time.Time) string { return at.UTC().Format("2006-01-02 15:04:05 UTC") }
