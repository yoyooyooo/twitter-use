// Package cli is the twitter command.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/yoyooyooo/twitter-use/internal/accounts"
	"github.com/yoyooyooo/twitter-use/internal/auth"
	"github.com/yoyooyooo/twitter-use/internal/client"
	"github.com/yoyooyooo/twitter-use/internal/config"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/model"
	"github.com/yoyooyooo/twitter-use/internal/output"
	"github.com/yoyooyooo/twitter-use/internal/provider"
	"github.com/yoyooyooo/twitter-use/internal/timeutil"
)

// Execute runs the CLI.
func Execute() int {
	root := newRoot()
	if err := root.Execute(); err != nil {
		return 1
	}
	return 0
}

// testClientOptions injects transport/clock hooks during package cli unit tests.
var testClientOptions []client.Option

// testProviderRegistry overrides DefaultRegistry in package cli unit tests.
var testProviderRegistry *provider.Registry

type app struct {
	json       bool
	yaml       bool
	compact    bool
	verbose    bool
	as         string
	configPath string
	out        io.Writer
	err        io.Writer
}

func newRoot() *cobra.Command {
	a := &app{out: os.Stdout, err: os.Stderr}
	root := &cobra.Command{
		Use:           "twitter",
		Short:         "Read and write X from the terminal",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			a.out = cmd.OutOrStdout()
			a.err = cmd.ErrOrStderr()
			if cmd.Name() == "mcp" {
				if a.json || a.yaml {
					return errs.Input("`twitter mcp` speaks JSON-RPC on stdout; omit --json and --yaml")
				}
				return nil
			}
			if _, err := output.Mode(a.json, a.yaml); err != nil {
				return err
			}
			return nil
		},
	}
	root.PersistentFlags().BoolVar(&a.json, "json", false, "Output JSON")
	root.PersistentFlags().BoolVar(&a.yaml, "yaml", false, "Output YAML")
	root.PersistentFlags().BoolVarP(&a.compact, "compact", "c", false, "Compact tweet JSON")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "Log request decisions to stderr")
	root.PersistentFlags().StringVar(&a.configPath, "config", "", "Config YAML path")
	root.PersistentFlags().StringVar(&a.as, "as", "", "Use this account alias or label for this command only")
	addRead(root, a)
	addWrite(root, a)
	addSkill(root)
	addMCP(root, a)
	root.SetOut(os.Stdout)
	root.SetErr(os.Stderr)
	return root
}

func (a *app) open(cmd *cobra.Command, usePool bool) (*client.Client, config.Config, error) {
	cfg := config.Load(a.configPath)
	// Validate list limits before loading credentials or bootstrapping a client.
	if cmd.Flags().Lookup("max") != nil {
		max, err := cmd.Flags().GetInt("max")
		if err != nil {
			return nil, cfg, err
		}
		if _, err := fetchCount(max, cfg); err != nil {
			return nil, cfg, err
		}
	}
	rate := client.Rate{
		RequestDelay:   time.Duration(cfg.RateLimit.RequestDelay * float64(time.Second)),
		MaxRetries:     cfg.RateLimit.MaxRetries,
		RetryBaseDelay: time.Duration(cfg.RateLimit.RetryBaseDelay * float64(time.Second)),
	}
	var opts []client.Option
	if cmd != nil && cmd.Context() != nil {
		opts = append(opts, client.WithContext(cmd.Context()))
	}
	if len(testClientOptions) > 0 {
		opts = append(opts, testClientOptions...)
	}
	var roster *accounts.Roster
	if a.as != "" || accounts.Configured() {
		var err error
		roster, err = accounts.LoadRoster()
		if err != nil {
			return nil, cfg, err
		}
	}
	if a.as != "" {
		account, err := roster.Resolve(a.as)
		if err != nil {
			return nil, cfg, err
		}
		log.Printf("Using requested account %s", accountName(account))
		api, err := client.New(credentials(account), nil, rate, opts...)
		return api, cfg, err
	}
	if usePool && roster != nil {
		pool, err := roster.Pool()
		if err != nil {
			return nil, cfg, err
		}
		first := pool.Accounts[0]
		api, err := client.New(credentials(first), pool, rate, opts...)
		return api, cfg, err
	}
	if !usePool {
		if session, ok := auth.FromEnv(); ok {
			log.Printf("Loaded cookies from environment variables")
			api, err := client.New(session.Credentials(), nil, rate, opts...)
			return api, cfg, err
		}
		if roster != nil {
			if primary := roster.Primary(); primary != nil {
				log.Printf("Using primary account %s", accountName(*primary))
				api, err := client.New(credentials(*primary), nil, rate, opts...)
				return api, cfg, err
			}
		}
	}
	session, err := a.identity(rate)
	if err != nil {
		return nil, cfg, err
	}
	api, err := client.New(session.Credentials(), nil, rate, opts...)
	return api, cfg, err
}

func (a *app) openPublic(cmd *cobra.Command) (*provider.Router, config.Config, error) {
	cfg := config.Load(a.configPath)
	if cmd != nil && cmd.Flags().Lookup("max") != nil {
		max, err := cmd.Flags().GetInt("max")
		if err != nil {
			return nil, cfg, err
		}
		if _, err := fetchCount(max, cfg); err != nil {
			return nil, cfg, err
		}
	}
	rate := client.Rate{
		RequestDelay:   time.Duration(cfg.RateLimit.RequestDelay * float64(time.Second)),
		MaxRetries:     cfg.RateLimit.MaxRetries,
		RetryBaseDelay: time.Duration(cfg.RateLimit.RetryBaseDelay * float64(time.Second)),
	}
	var opts []client.Option
	if cmd != nil && cmd.Context() != nil {
		opts = append(opts, client.WithContext(cmd.Context()))
	}
	if len(testClientOptions) > 0 {
		opts = append(opts, testClientOptions...)
	}
	httpDoer, sleepFn, nowFn := client.ProbeOptions(opts...)
	if httpDoer == nil {
		if err := client.ValidateProxy(); err != nil {
			return nil, cfg, err
		}
	}

	if a.as != "" {
		roster, err := accounts.LoadRoster()
		if err != nil {
			return nil, cfg, err
		}
		account, err := roster.Resolve(a.as)
		if err != nil {
			return nil, cfg, err
		}
		log.Printf("Using requested account %s", accountName(account))
		router, err := provider.NewRouter(testProviderRegistry, provider.BuildContext{
			Config:      cfg,
			PinnedChain: []string{provider.NameX},
			HTTP:        httpDoer,
			Sleep:       sleepFn,
			Now:         nowFn,
			UserAgent:   "twitter-use/" + Version,
			OpenX: func() (*client.Client, error) {
				api, newErr := client.New(credentials(account), nil, rate, opts...)
				if newErr != nil {
					return nil, provider.Fatal(newErr)
				}
				return api, nil
			},
		})
		return router, cfg, err
	}

	var roster *accounts.Roster
	if accounts.Configured() {
		var err error
		roster, err = accounts.LoadRoster()
		if err != nil {
			return nil, cfg, err
		}
	}
	router, err := provider.NewRouter(testProviderRegistry, provider.BuildContext{
		Config:    cfg,
		HTTP:      httpDoer,
		Sleep:     sleepFn,
		Now:       nowFn,
		UserAgent: "twitter-use/" + Version,
		OpenX: func() (*client.Client, error) {
			if roster != nil {
				pool, poolErr := roster.Pool()
				if poolErr != nil {
					return nil, poolErr
				}
				api, newErr := client.New(credentials(pool.Accounts[0]), pool, rate, opts...)
				if newErr != nil {
					return nil, provider.Fatal(newErr)
				}
				return api, nil
			}
			session, idErr := a.identity(rate)
			if idErr != nil {
				return nil, idErr
			}
			api, newErr := client.New(session.Credentials(), nil, rate, opts...)
			if newErr != nil {
				return nil, provider.Fatal(newErr)
			}
			return api, nil
		},
	})
	return router, cfg, err
}

func cmdContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func credentials(account accounts.Account) client.Credentials {
	return client.Credentials{AuthToken: account.AuthToken, CT0: account.CT0}
}

func accountName(account accounts.Account) string {
	if account.Alias != "" {
		return account.Alias
	}
	return account.Label
}

func (a *app) identity(rate client.Rate) (auth.Session, error) {
	if session, ok := auth.FromEnv(); ok {
		log.Printf("Loaded cookies from environment variables")
		return session, nil
	}
	sessions := auth.BrowserSessions()
	if label := rememberedIdentity(); label != "" {
		for _, session := range sessions {
			if accounts.Label(session.AuthToken) == label {
				log.Printf("Using remembered identity %s", label)
				return session, nil
			}
		}
	}
	var last error
	for _, session := range sessions {
		api, err := client.New(session.Credentials(), nil, rate, client.WithoutTransaction())
		if err != nil {
			last = err
			continue
		}
		profile, err := api.Me()
		if err != nil || profile.ScreenName == "" {
			if err != nil {
				last = err
			}
			continue
		}
		label := accounts.Label(session.AuthToken)
		_ = rememberIdentity(label)
		log.Printf("Selected browser identity %s @%s", label, profile.ScreenName)
		return session, nil
	}
	if last == nil {
		last = errs.Auth("no working browser login; set TWITTER_AUTH_TOKEN and TWITTER_CT0")
	}
	return auth.Session{}, last
}

func identityPath() string {
	return filepath.Join(accounts.ConfigDir(), "identity")
}

func rememberedIdentity() string {
	raw, err := os.ReadFile(identityPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func rememberIdentity(label string) error {
	path := identityPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(label+"\n"), 0o600)
}

func (a *app) fail(err error) error {
	if err == nil {
		return nil
	}
	payload := output.Failure(err, nil)
	wrote, emitErr := output.Emit(a.out, payload, a.json, a.yaml)
	if emitErr != nil {
		fmt.Fprintln(a.err, emitErr)
	}
	if !wrote {
		fmt.Fprintf(a.err, "error: %s\n", err)
	}
	return err
}

func (a *app) emit(payload any) error {
	wrote, err := output.Emit(a.out, payload, a.json, a.yaml)
	if err != nil {
		return err
	}
	if wrote {
		return nil
	}
	return errHuman
}

var errHuman = fmt.Errorf("human")

func (a *app) tweets(cmd *cobra.Command, usePool bool, label string, max int, full bool, outputFile string, fetch func(*client.Client, int) ([]model.Tweet, error)) error {
	api, cfg, err := a.open(cmd, usePool)
	if err != nil {
		return a.fail(err)
	}
	count, err := fetchCount(max, cfg)
	if err != nil {
		return a.fail(err)
	}
	tweets, err := fetch(api, count)
	if err != nil && len(tweets) == 0 {
		return a.fail(err)
	}
	return a.emitTweetList(api.FetchStatus(), label, tweets, full, outputFile, err)
}

func (a *app) publicTweets(
	cmd *cobra.Command,
	label string,
	max int,
	full bool,
	outputFile string,
	fetch func(*provider.Router, int) ([]model.Tweet, model.FetchStatus, error),
) error {
	router, cfg, err := a.openPublic(cmd)
	if err != nil {
		return a.fail(err)
	}
	count, err := fetchCount(max, cfg)
	if err != nil {
		return a.fail(err)
	}
	tweets, status, err := fetch(router, count)
	if err != nil && len(tweets) == 0 {
		return a.fail(err)
	}
	return a.emitTweetList(status, label, tweets, full, outputFile, err)
}

func (a *app) emitTweetList(status model.FetchStatus, label string, tweets []model.Tweet, full bool, outputFile string, err error) error {
	if outputFile != "" {
		if err := writeJSON(outputFile, output.Tweets(tweets)); err != nil {
			return a.fail(err)
		}
	}
	if a.compact {
		raw, _ := json.MarshalIndent(output.Compact(tweets), "", "  ")
		fmt.Fprintln(a.out, string(raw))
		return nil
	}
	payload := output.Success(output.Tweets(tweets))
	payload["pagination"] = paginationStatus(status, false)
	if err := a.emit(payload); err == nil {
		return nil
	}
	printTweets(a.out, label, tweets, full)
	if notice := paginationStatus(status, true); notice != nil {
		if msg, ok := notice["message"].(string); ok && msg != "" {
			fmt.Fprintln(a.err, msg)
		}
	}
	if err != nil && !isHuman(err) {
		return a.fail(err)
	}
	return nil
}

func isHuman(err error) bool { return err == errHuman }

func fetchCount(max int, cfg config.Config) (int, error) {
	count := cfg.Fetch.Count
	if max != 0 {
		if max < 0 {
			return 0, errs.Input("--max must be greater than 0")
		}
		count = max
	}
	if count < 1 {
		count = 1
	}
	return client.EnforceCount(count)
}

func pagination(api *client.Client, withMessage bool) map[string]any {
	return paginationStatus(api.FetchStatus(), withMessage)
}

func paginationStatus(status model.FetchStatus, withMessage bool) map[string]any {
	if status.Stop == "" {
		status.Stop = "complete"
	}
	notice := map[string]any{
		"requested": status.Requested, "returned": status.Returned,
		"stop": status.Stop, "nextCursor": status.NextCursor,
	}
	if status.Provider != "" {
		notice["provider"] = status.Provider
	}
	if status.Stop != "complete" && status.Stop != "max_count" && status.Stop != "since_reached" {
		notice["truncated"] = true
		notice["reason"] = status.Stop
	}
	if withMessage {
		if msg := stopMessage(status.Stop); msg != "" && status.Stop != "max_count" && status.Stop != "complete" {
			notice["message"] = msg
		}
	}
	return notice
}

func stopMessage(stop string) string {
	switch stop {
	case "rate_limited":
		return "Partial result: pooled accounts are rate-limited. The primary login was not used."
	case "empty_page":
		return "Stopped: later pages kept a cursor but contained no new items."
	case "cursor_stalled":
		return "Stopped: the pagination cursor did not advance."
	case "source_exhausted":
		return "Stopped: the endpoint returned no further page."
	case "attempt_limit":
		return "Stopped: reached the pagination attempt limit before the requested count."
	case "max_count":
		return "Stopped at the requested count. Pass --cursor to continue."
	case "since_reached":
		return "Stopped: reached --since."
	default:
		return ""
	}
}

func printTweets(w io.Writer, label string, tweets []model.Tweet, full bool) {
	fmt.Fprintf(w, "%s — %d\n", label, len(tweets))
	for i, tweet := range tweets {
		text := tweet.Text
		if !full {
			text = strings.ReplaceAll(text, "\n", " ")
			if len([]rune(text)) > 100 {
				text = string([]rune(text)[:97]) + "..."
			}
		}
		fmt.Fprintf(w, "%d\t@%s\t%s\t❤%d\t%s\n", i+1, tweet.Author.ScreenName, timeutil.Relative(tweet.CreatedAt), tweet.Metrics.Likes, text)
	}
}

func writeJSON(path string, data any) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func tweetID(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "/status/") {
		parts := strings.Split(value, "/status/")
		value = parts[len(parts)-1]
	}
	value = strings.SplitN(value, "?", 2)[0]
	value = strings.Trim(value, "/")
	if value == "" || !allDigits(value) {
		return "", errs.Input("tweet id must be numeric or a status URL")
	}
	return value, nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
