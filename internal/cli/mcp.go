package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/yoyooyooo/twitter-use/internal/errs"
	"github.com/yoyooyooo/twitter-use/internal/mcp"
	"github.com/yoyooyooo/twitter-use/internal/output"
)

// Version is reported in MCP serverInfo.
const Version = "0.1.10"

const mcpInstructions = "Read and act on X (Twitter) with public reads separated from the primary identity. " +
	"Public reads (search, tweet, article, and user/posts/followers/following/likes when screen_name is set) route through the public provider chain (rotating pooled X accounts and automatically falling back to FxTwitter for user, posts, tweet, article, followers, and following when pooled accounts are unavailable or rate-limited); do not switch accounts manually. " +
	"Identity operations (whoami, home [the home feed timeline: 'for-you' or 'following' via type/tab/feed; there is no separate 'feed' tool], bookmarks, bookmark_folders, user/posts/followers/following/likes without screen_name, and reversible writes like/unlike/bookmark/unbookmark/retweet/unretweet/follow/unfollow) stay on the primary account; omit 'as' for normal use and pass 'as' only to pin a specific alias or 12-hex label for one call. " +
	"Pagination uses max (1..500, default 50) and cursor (from pagination.nextCursor). There are no tools to post, reply, quote, or delete."

func addMCP(root *cobra.Command, a *app) {
	root.AddCommand(&cobra.Command{
		Use:   "mcp",
		Short: "Serve the Model Context Protocol over stdio",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			prevOut := log.Writer()
			log.SetOutput(cmd.ErrOrStderr())
			defer log.SetOutput(prevOut)

			base := cmd.Context()
			if base == nil {
				base = context.Background()
			}
			ctx, stop := signal.NotifyContext(base, os.Interrupt, syscall.SIGTERM)
			defer stop()

			srv := newMCPServer(a.configPath, a.as, cmd.ErrOrStderr())
			return srv.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	})
}

type mcpRunner struct {
	configPath string
	defaultAs  string
	errOut     io.Writer
}

func newMCPServer(configPath, defaultAs string, errOut io.Writer) *mcp.Server {
	r := &mcpRunner{configPath: configPath, defaultAs: defaultAs, errOut: errOut}
	return &mcp.Server{
		Name:         "twitter-use",
		Version:      Version,
		Instructions: mcpInstructions,
		Tools:        r.tools(),
		Resources: []mcp.Resource{
			{
				URI:         "twitter://skill",
				Name:        "twitter-use agent guide",
				Description: "Account selection, public pool rotation, and pagination rules shipped with this binary.",
				MIMEType:    "text/markdown",
				Read: func(_ context.Context) (string, error) {
					return skillText, nil
				},
			},
		},
	}
}

func readOnlyAnnotations(openWorld bool) *mcp.ToolAnnotations {
	ro, destr, idem := true, false, true
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    &ro,
		DestructiveHint: &destr,
		IdempotentHint:  &idem,
		OpenWorldHint:   &openWorld,
	}
}

func writeAnnotations() *mcp.ToolAnnotations {
	ro, destr, idem, open := false, false, true, true
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    &ro,
		DestructiveHint: &destr,
		IdempotentHint:  &idem,
		OpenWorldHint:   &open,
	}
}

func (r *mcpRunner) tools() []mcp.Tool {
	asProp := map[string]any{
		"type":        "string",
		"description": "Account alias or 12-hex label override for this single call. Omit to use primary/pool defaults.",
	}
	maxProp := map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     500,
		"description": "Maximum items to return (default 50, ceiling 500).",
	}
	cursorProp := map[string]any{
		"type":        "string",
		"description": "Resume pagination cursor from pagination.nextCursor.",
	}
	sinceProp := map[string]any{
		"type":        "string",
		"description": "Keep items at or after this date/time (YYYY-MM-DD or RFC3339).",
	}
	untilProp := map[string]any{
		"type":        "string",
		"description": "Keep items at or before this date/time (YYYY-MM-DD or RFC3339).",
	}
	compactProp := map[string]any{
		"type":        "boolean",
		"description": "Return compact post summaries instead of full post objects.",
	}
	screenProp := map[string]any{
		"type":        "string",
		"description": "Account handle (with or without '@'). Omit to use the current identity; set to read via public read providers.",
	}
	postIDProp := map[string]any{
		"type":        "string",
		"description": "Numeric post ID or full X/Twitter status URL.",
	}

	return []mcp.Tool{
		{
			Name:        "skill",
			Description: "Return the built-in twitter-use agent guide covering identity rules, public pool rotation, and pagination.",
			InputSchema: objectSchema(nil, nil),
			Annotations: readOnlyAnnotations(false),
			Handler: func(_ context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return mcp.Result{Text: skillText}
			},
		},
		{
			Name:        "whoami",
			Description: "Show the current identity account used for home, bookmarks, and writes.",
			InputSchema: objectSchema(map[string]any{"as": asProp}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, false, []string{"whoami"})
			},
		},
		{
			Name:        "home",
			Description: "Read the home feed timeline ('for-you' or 'following') for the current identity (use this tool for home/feed requests; accepts 'type', 'tab', or 'feed').",
			InputSchema: objectSchema(map[string]any{
				"type":    map[string]any{"type": "string", "enum": []string{"for-you", "following"}, "description": "Home feed tab: 'for-you' (default) or 'following'."},
				"tab":     map[string]any{"type": "string", "enum": []string{"for-you", "following"}, "description": "Alias for 'type': 'for-you' (default) or 'following'."},
				"feed":    map[string]any{"type": "string", "enum": []string{"for-you", "following"}, "description": "Alias for 'type': 'for-you' (default) or 'following'."},
				"max":     maxProp,
				"cursor":  cursorProp,
				"since":   sinceProp,
				"until":   untilProp,
				"compact": compactProp,
				"as":      asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				feedType := resolveHomeFeedType(ar)
				cmdArgs := ar.pageArgs("home", true)
				if feedType != "" {
					cmdArgs = append(cmdArgs, "--type="+feedType)
				}
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		{
			Name:        "bookmarks",
			Description: "Read bookmarked posts for the current identity.",
			InputSchema: objectSchema(map[string]any{
				"max":     maxProp,
				"cursor":  cursorProp,
				"since":   sinceProp,
				"until":   untilProp,
				"compact": compactProp,
				"as":      asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				cmdArgs := ar.pageArgs("bookmarks", true)
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		{
			Name:        "bookmark_folders",
			Description: "List bookmark folders for the current identity, or read posts in one folder when folder_id is provided.",
			InputSchema: objectSchema(map[string]any{
				"folder_id": map[string]any{"type": "string", "description": "Bookmark folder ID. Omit to list folders; set to fetch posts in that folder."},
				"max":       maxProp,
				"cursor":    cursorProp,
				"since":     sinceProp,
				"until":     untilProp,
				"as":        asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				folderID := strings.TrimSpace(ar.optString("folder_id"))
				cmdArgs := []string{"bookmarks", "folders"}
				cmdArgs = append(cmdArgs, ar.pageFlagsOnly(true)...)
				if folderID != "" {
					cmdArgs = append(cmdArgs, "--", folderID)
				}
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, false, cmdArgs)
			},
		},
		{
			Name:        "search",
			Description: "Search public posts on X using the pooled accounts.",
			InputSchema: objectSchema(map[string]any{
				"query":        map[string]any{"type": "string", "description": "Search query text. Provide query or at least one filter."},
				"product":      map[string]any{"type": "string", "enum": []string{"Top", "Latest", "Photos", "Videos"}, "description": "Search tab: Top (default), Latest, Photos, or Videos."},
				"from":         map[string]any{"type": "string", "description": "Only posts authored by this handle."},
				"to":           map[string]any{"type": "string", "description": "Only replies to this handle."},
				"lang":         map[string]any{"type": "string", "description": "Language code (e.g. en, zh, ja)."},
				"since":        map[string]any{"type": "string", "description": "YYYY-MM-DD lower date bound sent to X as since:."},
				"until":        map[string]any{"type": "string", "description": "YYYY-MM-DD upper date bound sent to X as until:."},
				"has":          map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"links", "images", "videos", "media"}}, "description": "Require media or links."},
				"exclude":      map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"retweets", "replies", "links"}}, "description": "Exclude retweets, replies, or links."},
				"min_likes":    map[string]any{"type": "integer", "minimum": 0, "description": "Minimum likes."},
				"min_retweets": map[string]any{"type": "integer", "minimum": 0, "description": "Minimum reposts."},
				"max":          maxProp,
				"cursor":       cursorProp,
				"compact":      compactProp,
				"as":           asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				query := ar.optString("query")
				product := ar.optEnum("product", []string{"Top", "Latest", "Photos", "Videos"})
				from := ar.optString("from")
				to := ar.optString("to")
				lang := ar.optString("lang")
				has := ar.optStringSlice("has")
				exclude := ar.optStringSlice("exclude")
				minLikes, hasMinLikes := ar.optInt("min_likes")
				minRTs, hasMinRTs := ar.optInt("min_retweets")
				cmdArgs := ar.pageArgs("search", true)
				if product != "" {
					cmdArgs = append(cmdArgs, "--product="+product)
				}
				if from != "" {
					cmdArgs = append(cmdArgs, "--from="+from)
				}
				if to != "" {
					cmdArgs = append(cmdArgs, "--to="+to)
				}
				if lang != "" {
					cmdArgs = append(cmdArgs, "--lang="+lang)
				}
				for _, v := range has {
					cmdArgs = append(cmdArgs, "--has="+v)
				}
				for _, v := range exclude {
					cmdArgs = append(cmdArgs, "--exclude="+v)
				}
				if hasMinLikes {
					cmdArgs = append(cmdArgs, fmt.Sprintf("--min-likes=%d", minLikes))
				}
				if hasMinRTs {
					cmdArgs = append(cmdArgs, fmt.Sprintf("--min-retweets=%d", minRTs))
				}
				if query != "" {
					cmdArgs = append(cmdArgs, "--", query)
				}
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		{
			Name:        "tweet",
			Description: "Fetch a post, its ancestor chain, and its replies via public read providers.",
			InputSchema: objectSchema(map[string]any{
				"id":      postIDProp,
				"ranking": map[string]any{"type": "string", "enum": []string{"Relevance", "Recency"}, "description": "Reply ordering: Relevance (default) or Recency."},
				"max":     maxProp,
				"cursor":  cursorProp,
				"since":   sinceProp,
				"until":   untilProp,
				"compact": compactProp,
				"as":      asProp,
			}, []string{"id"}),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				id := ar.reqString("id")
				ranking := ar.optEnum("ranking", []string{"Relevance", "Recency"})
				cmdArgs := ar.pageArgs("tweet", true)
				if ranking != "" {
					cmdArgs = append(cmdArgs, "--ranking="+ranking)
				}
				cmdArgs = append(cmdArgs, "--", id)
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		{
			Name:        "article",
			Description: "Fetch a long-form X Article by post ID or status URL via public read providers.",
			InputSchema: objectSchema(map[string]any{
				"id":       postIDProp,
				"markdown": map[string]any{"type": "boolean", "description": "Return Markdown text instead of the JSON tweet envelope."},
				"as":       asProp,
			}, []string{"id"}),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				id := ar.reqString("id")
				md := ar.optBool("markdown")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				cmdArgs := []string{"article"}
				if md {
					cmdArgs = append(cmdArgs, "--markdown")
				}
				cmdArgs = append(cmdArgs, "--", id)
				return r.run(ctx, as, false, cmdArgs)
			},
		},
		{
			Name:        "user",
			Description: "Fetch a user profile. Omit screen_name for the current identity; set screen_name to read via public read providers.",
			InputSchema: objectSchema(map[string]any{
				"screen_name": screenProp,
				"as":          asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				screen := strings.TrimSpace(ar.optString("screen_name"))
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				cmdArgs := []string{"user"}
				if screen != "" {
					cmdArgs = append(cmdArgs, "--", screen)
				}
				return r.run(ctx, as, false, cmdArgs)
			},
		},
		{
			Name:        "posts",
			Description: "Read posts by a user. Omit screen_name for the current identity; set screen_name to read via public read providers.",
			InputSchema: objectSchema(map[string]any{
				"screen_name":  screenProp,
				"with_replies": map[string]any{"type": "boolean", "description": "Include replies written by this account."},
				"max":          maxProp,
				"cursor":       cursorProp,
				"since":        sinceProp,
				"until":        untilProp,
				"compact":      compactProp,
				"as":           asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				screen := strings.TrimSpace(ar.optString("screen_name"))
				withReplies := ar.optBool("with_replies")
				cmdArgs := ar.pageArgs("posts", true)
				if withReplies {
					cmdArgs = append(cmdArgs, "--with-replies")
				}
				if screen != "" {
					cmdArgs = append(cmdArgs, "--", screen)
				}
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		{
			Name:        "likes",
			Description: "Read liked posts. Omit screen_name for the current identity; set screen_name to read via the public pool.",
			InputSchema: objectSchema(map[string]any{
				"screen_name": screenProp,
				"max":         maxProp,
				"cursor":      cursorProp,
				"since":       sinceProp,
				"until":       untilProp,
				"compact":     compactProp,
				"as":          asProp,
			}, nil),
			Annotations: readOnlyAnnotations(true),
			Handler: func(ctx context.Context, args map[string]any) mcp.Result {
				ar := newArgReader(args)
				screen := strings.TrimSpace(ar.optString("screen_name"))
				cmdArgs := ar.pageArgs("likes", true)
				if screen != "" {
					cmdArgs = append(cmdArgs, "--", screen)
				}
				compact := ar.optBool("compact")
				as := ar.optString("as")
				if err := ar.finish(); err != nil {
					return errorResult(err)
				}
				return r.run(ctx, as, compact, cmdArgs)
			},
		},
		r.relationTool("followers", "List followers of an account. Omit screen_name for the current identity; set screen_name to read via public read providers.", screenProp, maxProp, cursorProp, asProp),
		r.relationTool("following", "List accounts followed by an account. Omit screen_name for the current identity; set screen_name to read via public read providers.", screenProp, maxProp, cursorProp, asProp),
		r.postWriteTool("like", "Like a post as the current identity.", postIDProp, asProp),
		r.postWriteTool("unlike", "Remove a like from a post as the current identity.", postIDProp, asProp),
		r.postWriteTool("retweet", "Repost a post as the current identity.", postIDProp, asProp),
		r.postWriteTool("unretweet", "Undo a repost as the current identity.", postIDProp, asProp),
		r.postWriteTool("bookmark", "Bookmark a post as the current identity.", postIDProp, asProp),
		r.postWriteTool("unbookmark", "Remove a bookmark from a post as the current identity.", postIDProp, asProp),
		r.userWriteTool("follow", "Follow an account as the current identity.", asProp),
		r.userWriteTool("unfollow", "Unfollow an account as the current identity.", asProp),
	}
}

func (r *mcpRunner) relationTool(name, desc string, screenProp, maxProp, cursorProp, asProp map[string]any) mcp.Tool {
	return mcp.Tool{
		Name:        name,
		Description: desc,
		InputSchema: objectSchema(map[string]any{
			"screen_name": screenProp,
			"max":         maxProp,
			"cursor":      cursorProp,
			"as":          asProp,
		}, nil),
		Annotations: readOnlyAnnotations(true),
		Handler: func(ctx context.Context, args map[string]any) mcp.Result {
			ar := newArgReader(args)
			screen := strings.TrimSpace(ar.optString("screen_name"))
			cmdArgs := ar.pageArgs(name, false)
			if screen != "" {
				cmdArgs = append(cmdArgs, "--", screen)
			}
			as := ar.optString("as")
			if err := ar.finish(); err != nil {
				return errorResult(err)
			}
			return r.run(ctx, as, false, cmdArgs)
		},
	}
}

func (r *mcpRunner) postWriteTool(name, desc string, postIDProp, asProp map[string]any) mcp.Tool {
	return mcp.Tool{
		Name:        name,
		Description: desc,
		InputSchema: objectSchema(map[string]any{
			"id": postIDProp,
			"as": asProp,
		}, []string{"id"}),
		Annotations: writeAnnotations(),
		Handler: func(ctx context.Context, args map[string]any) mcp.Result {
			ar := newArgReader(args)
			id := ar.reqString("id")
			as := ar.optString("as")
			if err := ar.finish(); err != nil {
				return errorResult(err)
			}
			return r.run(ctx, as, false, []string{name, "--", id})
		},
	}
}

func (r *mcpRunner) userWriteTool(name, desc string, asProp map[string]any) mcp.Tool {
	return mcp.Tool{
		Name:        name,
		Description: desc,
		InputSchema: objectSchema(map[string]any{
			"screen_name": map[string]any{
				"type":        "string",
				"description": "Account handle (with or without '@').",
			},
			"as": asProp,
		}, []string{"screen_name"}),
		Annotations: writeAnnotations(),
		Handler: func(ctx context.Context, args map[string]any) mcp.Result {
			ar := newArgReader(args)
			screen := strings.TrimSpace(ar.reqString("screen_name"))
			as := ar.optString("as")
			if err := ar.finish(); err != nil {
				return errorResult(err)
			}
			return r.run(ctx, as, false, []string{name, "--", screen})
		},
	}
}

func resolveHomeFeedType(ar *argReader) string {
	type param struct {
		key string
		val string
	}
	candidates := []param{
		{key: "type", val: strings.TrimSpace(ar.optString("type"))},
		{key: "tab", val: strings.TrimSpace(ar.optString("tab"))},
		{key: "feed", val: strings.TrimSpace(ar.optString("feed"))},
	}
	if ar.err != nil {
		return ""
	}
	var provided []param
	for _, c := range candidates {
		if c.val != "" {
			provided = append(provided, c)
		}
	}
	if len(provided) >= 2 {
		first := provided[0].val
		conflict := false
		for _, p := range provided[1:] {
			if p.val != first {
				conflict = true
				break
			}
		}
		if conflict {
			parts := make([]string, 0, len(provided))
			for _, p := range provided {
				parts = append(parts, fmt.Sprintf("%s=%q", p.key, p.val))
			}
			ar.setErr(errs.Input(fmt.Sprintf("conflicting home feed parameters (%s); pass matching values or only one of type, tab, or feed", strings.Join(parts, ", "))))
			return ""
		}
	}
	resolvedKey := "type"
	resolvedVal := "for-you"
	if len(provided) > 0 {
		resolvedKey = provided[0].key
		resolvedVal = provided[0].val
	}
	allowed := []string{"for-you", "following"}
	if !slices.Contains(allowed, resolvedVal) {
		ar.setErr(errs.Input(fmt.Sprintf("%s must be one of: %s", resolvedKey, strings.Join(allowed, ", "))))
		return ""
	}
	return resolvedVal
}

func (r *mcpRunner) run(ctx context.Context, asOverride string, compact bool, subArgs []string) mcp.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	argv := []string{"--json"}
	if compact {
		argv = append(argv, "--compact")
	}
	if r.configPath != "" {
		argv = append(argv, "--config="+r.configPath)
	}
	selectedAs := strings.TrimSpace(asOverride)
	if selectedAs == "" {
		selectedAs = strings.TrimSpace(r.defaultAs)
	}
	if selectedAs != "" {
		argv = append(argv, "--as="+selectedAs)
	}
	argv = append(argv, subArgs...)

	var out bytes.Buffer
	errSink := r.errOut
	if errSink == nil {
		errSink = io.Discard
	}
	root := newRoot()
	root.SetOut(&out)
	root.SetErr(errSink)
	root.SetArgs(argv)
	err := root.ExecuteContext(ctx)

	text := strings.TrimSpace(out.String())
	if err != nil {
		if text == "" {
			return errorResult(err)
		}
		return mcp.Result{Text: compactJSONOrRaw(text), IsError: true}
	}
	return mcp.Result{Text: compactJSONOrRaw(text)}
}

func errorResult(err error) mcp.Result {
	payload := output.Failure(err, nil)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
	return mcp.Result{Text: strings.TrimSpace(buf.String()), IsError: true}
}

func compactJSONOrRaw(text string) string {
	if text == "" || (text[0] != '{' && text[0] != '[') {
		return text
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(text)); err == nil {
		return compact.String()
	}
	return text
}

func objectSchema(props map[string]any, required []string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

type argReader struct {
	raw  map[string]any
	used map[string]bool
	err  error
}

func newArgReader(args map[string]any) *argReader {
	if args == nil {
		args = map[string]any{}
	}
	return &argReader{raw: args, used: map[string]bool{}}
}

func (a *argReader) setErr(err error) {
	if a.err == nil {
		a.err = err
	}
}

func (a *argReader) reqString(key string) string {
	v := a.optString(key)
	if a.err == nil && strings.TrimSpace(v) == "" {
		a.setErr(errs.Input(fmt.Sprintf("%s is required", key)))
	}
	return v
}

func (a *argReader) optString(key string) string {
	a.used[key] = true
	raw, ok := a.raw[key]
	if !ok || raw == nil {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		a.setErr(errs.Input(fmt.Sprintf("%s must be a string", key)))
		return ""
	}
	return s
}

func (a *argReader) optEnum(key string, allowed []string) string {
	s := a.optString(key)
	if a.err != nil || s == "" {
		return ""
	}
	if !slices.Contains(allowed, s) {
		a.setErr(errs.Input(fmt.Sprintf("%s must be one of: %s", key, strings.Join(allowed, ", "))))
		return ""
	}
	return s
}

func (a *argReader) optBool(key string) bool {
	a.used[key] = true
	raw, ok := a.raw[key]
	if !ok || raw == nil {
		return false
	}
	b, ok := raw.(bool)
	if !ok {
		a.setErr(errs.Input(fmt.Sprintf("%s must be a boolean", key)))
		return false
	}
	return b
}

func (a *argReader) optInt(key string) (int, bool) {
	a.used[key] = true
	raw, ok := a.raw[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch n := raw.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		if f, err := n.Float64(); err == nil && math.Trunc(f) == f {
			return int(f), true
		}
	case float64:
		if math.Trunc(n) == n {
			return int(n), true
		}
	}
	a.setErr(errs.Input(fmt.Sprintf("%s must be an integer", key)))
	return 0, false
}

func (a *argReader) optStringSlice(key string) []string {
	a.used[key] = true
	raw, ok := a.raw[key]
	if !ok || raw == nil {
		return nil
	}
	switch list := raw.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				a.setErr(errs.Input(fmt.Sprintf("%s must contain only strings", key)))
				return nil
			}
			out = append(out, s)
		}
		return out
	default:
		a.setErr(errs.Input(fmt.Sprintf("%s must be an array of strings", key)))
		return nil
	}
}

func (a *argReader) pageArgs(subcmd string, timed bool) []string {
	out := []string{subcmd}
	return append(out, a.pageFlagsOnly(timed)...)
}

func (a *argReader) pageFlagsOnly(timed bool) []string {
	var out []string
	if max, ok := a.optInt("max"); ok {
		if max < 1 {
			a.setErr(errs.Input("max must be greater than 0"))
		} else {
			out = append(out, "--max="+strconv.Itoa(max))
		}
	}
	if cursor := a.optString("cursor"); cursor != "" {
		out = append(out, "--cursor="+cursor)
	}
	if timed {
		if since := a.optString("since"); since != "" {
			out = append(out, "--since="+since)
		}
		if until := a.optString("until"); until != "" {
			out = append(out, "--until="+until)
		}
	}
	return out
}

func (a *argReader) finish() error {
	if a.err != nil {
		return a.err
	}
	var unknown []string
	for k := range a.raw {
		if !a.used[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return errs.Input(fmt.Sprintf("unknown argument(s): %s", strings.Join(unknown, ", ")))
	}
	return nil
}
