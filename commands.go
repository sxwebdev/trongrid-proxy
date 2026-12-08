package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"
)

const appDescription = `Sends any request to TronGrid with your API keys, switching to another key when
one is rate limited. TronGrid's answer goes to stdout unchanged; errors go to
stderr as one line of JSON: {"error":{"kind":"...","message":"..."}}.

Examples:
  trongrid-proxy get /v1/accounts/T.../transactions/trc20 -q limit=200
  trongrid-proxy get /v1/accounts/T.../transactions --all > txs.jsonl
  trongrid-proxy post /wallet/getblockbynum -d '{"num":70000000}'
  trongrid-proxy post /jsonrpc -d '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}'
  seq -f %.0f 70000000 70000099 | sed 's|.*|{"id":&,"path":"/wallet/getblockbynum","body":{"num":&}}|' | trongrid-proxy batch
  trongrid-proxy serve

Exit codes:
  0 ok             3 no_keys: no usable keys
  1 usage          4 rate_limited: all keys are limited until the timeout
  2 refused        5 network: TronGrid is unreachable or answers 5xx
                   6 partial: some requests of a batch failed`

type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
}

func newApp(stdin io.Reader, stdout, stderr io.Writer) *cli.Command {
	a := &app{stdin, stdout, stderr}
	root := &cli.Command{
		Name:        "trongrid-proxy",
		Usage:       "any TronGrid request, with API key rotation",
		Description: appDescription,
		Version:     appVersion(),
		Reader:      stdin,
		Writer:      stdout,
		ErrWriter:   stderr,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Usage: "config `FILE` (default: ~/.config/trongrid-proxy/config.yaml)", Sources: cli.EnvVars("TRONGRID_PROXY_CONFIG")},
			&cli.StringFlag{Name: "url", Usage: "TronGrid `URL` (default: url of the config, then " + defaultURL + ")", Sources: cli.EnvVars("TRONGRID_PROXY_URL")},
			&cli.DurationFlag{Name: "timeout", Value: time.Minute, Usage: "limit for one request, including waiting out rate limits and retries"},
		},
		Commands: []*cli.Command{
			{
				Name: "get", Usage: "send a GET request", ArgsUsage: "PATH",
				Flags: []cli.Flag{
					queryFlag(),
					&cli.BoolFlag{Name: "all", Usage: "fetch all pages of a /v1 list and print its items as JSONL"},
					&cli.IntFlag{Name: "max-pages", Usage: "stop --all after `N` pages (0: no limit)"},
				},
				Action: a.get,
			},
			{
				Name: "post", Usage: "send a POST request", ArgsUsage: "PATH",
				Flags: []cli.Flag{
					queryFlag(),
					&cli.StringFlag{Name: "data", Aliases: []string{"d"}, Value: "{}", Usage: "`JSON` body, @FILE, or - for stdin"},
				},
				Action: a.post,
			},
			{
				Name: "batch", Usage: "run many requests in parallel: JSONL in, JSONL out",
				Description: `Input, one request per line (method defaults to POST with a body, GET without):
  {"id":1,"path":"/wallet/getblockbynum","body":{"num":1}}
  {"id":"a","path":"/v1/accounts/T...","query":{"only_confirmed":true}}

Output, one line per request in the order of completion; id is the line number
when the request has none:
  {"id":1,"status":200,"body":{...}}
  {"id":"a","status":400,"body":{...},"error":{"kind":"refused","message":"...","status":400}}

With --all there is one line per page, the pages of a request in their order. A
list that stopped early (--max-pages or an error) has in its last line the
"fingerprint" to continue with, as a query parameter of the same request.`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "file", Aliases: []string{"f"}, Value: "-", Usage: "read requests from `FILE` (-: stdin)"},
					&cli.IntFlag{Name: "concurrency", Aliases: []string{"c"}, Value: 10, Usage: "requests in flight"},
					&cli.BoolFlag{Name: "all", Usage: "fetch all pages of every request, which must be a /v1 list"},
					&cli.IntFlag{Name: "max-pages", Usage: "stop --all after `N` pages of a request (0: no limit)"},
				},
				Action: a.batch,
			},
			{
				Name: "serve", Usage: "run a local HTTP proxy that adds the keys",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "listen", Aliases: []string{"l"}, Value: "127.0.0.1:8090", Usage: "`ADDRESS` to listen on; anyone who can reach it uses your keys"},
				},
				Action: a.serve,
			},
			{
				Name: "keys", Usage: "manage API keys",
				Commands: []*cli.Command{
					{Name: "add", Usage: "add keys; without arguments asks for them, keeping them out of the shell history", ArgsUsage: "[KEY...]", Action: a.keysAdd},
					{Name: "list", Usage: "print the config path and the masked keys", Action: a.keysList},
					{Name: "remove", Usage: "remove keys", ArgsUsage: "KEY...", Action: a.keysRemove},
					{
						Name: "validate", Usage: "check every key and remove those TronGrid rejects",
						Flags:  []cli.Flag{&cli.BoolFlag{Name: "dry-run", Usage: "only report"}},
						Action: a.keysValidate,
					},
				},
			},
		},
	}
	setup(root)
	return root
}

// setup applies what urfave/cli does not inherit, and keeps usage errors and
// unknown commands out of stdout.
func setup(cmd *cli.Command) {
	cmd.DisableSliceFlagSeparator = true
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	cmd.OnUsageError = func(_ context.Context, cmd *cli.Command, err error, _ bool) error {
		return errorf(kindUsage, "%s: %s", cmd.FullName(), err)
	}
	if cmd.Action == nil {
		cmd.Action = func(_ context.Context, cmd *cli.Command) error {
			if cmd.Args().Present() {
				return errorf(kindUsage, "%s: unknown command %q", cmd.FullName(), cmd.Args().First())
			}
			return cli.ShowSubcommandHelp(cmd)
		}
	}
	for _, sub := range cmd.Commands {
		setup(sub)
	}
}

func queryFlag() cli.Flag {
	return &cli.StringSliceFlag{Name: "query", Aliases: []string{"q"}, Usage: "query parameter `NAME=VALUE` (repeatable)"}
}

// version is set by release builds: -ldflags "-X main.version=v1.2.3".
var version string

func appVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "devel"
}

func (a *app) get(ctx context.Context, cmd *cli.Command) error {
	r, err := newRequest(cmd, http.MethodGet)
	if err != nil {
		return err
	}
	if cmd.Int("max-pages") < 0 {
		return errorf(kindUsage, "--max-pages must not be negative")
	}
	c, err := client(cmd)
	if err != nil {
		return err
	}
	if !cmd.Bool("all") {
		return a.send(ctx, c, r)
	}

	next, err := fetchAll(ctx, c, r, a.stdout, cmd.Int("max-pages"))
	if next != "" {
		_, _ = fmt.Fprintf(a.stderr, "there is more: continue with -q fingerprint=%s\n", next)
	}
	return err
}

func (a *app) post(ctx context.Context, cmd *cli.Command) error {
	r, err := newRequest(cmd, http.MethodPost)
	if err != nil {
		return err
	}
	if r.Body, err = a.readData(cmd.String("data")); err != nil {
		return err
	}
	c, err := client(cmd)
	if err != nil {
		return err
	}
	return a.send(ctx, c, r)
}

// send prints the answer even when it is a refusal.
func (a *app) send(ctx context.Context, c *Client, r Request) error {
	resp, err := c.Do(ctx, r)
	if err != nil {
		return err
	}
	body := resp.Body
	if len(body) > 0 && body[len(body)-1] != '\n' {
		body = append(body, '\n')
	}
	if _, err := a.stdout.Write(body); err != nil {
		return err
	}
	return resp.Err()
}

func (a *app) batch(ctx context.Context, cmd *cli.Command) error {
	if cmd.Int("concurrency") < 1 {
		return errorf(kindUsage, "--concurrency must be positive")
	}
	if cmd.Int("max-pages") < 0 {
		return errorf(kindUsage, "--max-pages must not be negative")
	}
	c, err := client(cmd)
	if err != nil {
		return err
	}
	in := a.stdin
	if name := cmd.String("file"); name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	return runBatch(ctx, c, in, a.stdout, batchOptions{
		concurrency: cmd.Int("concurrency"),
		all:         cmd.Bool("all"),
		maxPages:    cmd.Int("max-pages"),
	})
}

func (a *app) serve(ctx context.Context, cmd *cli.Command) error {
	c, err := client(cmd)
	if err != nil {
		return err
	}
	return serve(ctx, c, cmd.String("listen"), a.stderr)
}

func (a *app) keysAdd(ctx context.Context, cmd *cli.Command) error {
	added := cmd.Args().Slice()
	if len(added) == 0 {
		text, err := a.readKeys(ctx)
		if err != nil {
			return err
		}
		added = []string{text}
	}
	added = strings.FieldsFunc(strings.Join(added, ","), func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	if len(added) == 0 {
		return errorf(kindUsage, "no keys given")
	}

	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	before := len(cfg.Keys)
	if cfg.Keys, err = addKeys(cfg.Keys, added); err != nil {
		return err
	}
	if len(cfg.Keys) > before {
		if err := saveConfig(path, cfg); err != nil {
			return err
		}
	}
	return a.print(struct {
		Added int `json:"added"`
		Total int `json:"total"`
	}{len(cfg.Keys) - before, len(cfg.Keys)})
}

// readKeys asks for the keys on a terminal, and reads all of stdin otherwise.
func (a *app) readKeys(ctx context.Context) (string, error) {
	if f, ok := a.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return promptHidden(ctx, f, a.stderr, "Paste API keys (commas or new lines, input is hidden) and press Enter: ")
	}
	data, err := io.ReadAll(a.stdin)
	return string(data), err
}

func (a *app) keysList(_ context.Context, cmd *cli.Command) error {
	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	masked := make([]string, len(cfg.Keys))
	for i, key := range cfg.Keys {
		masked[i] = maskKey(key)
	}
	return a.print(struct {
		Config string   `json:"config"`
		Total  int      `json:"total"`
		Keys   []string `json:"keys"`
	}{path, len(masked), masked})
}

func (a *app) keysRemove(_ context.Context, cmd *cli.Command) error {
	if !cmd.Args().Present() {
		return errorf(kindUsage, "expected at least one KEY")
	}
	path, removed, total, err := removeKeys(cmd, cmd.Args().Slice())
	if err != nil {
		return err
	}
	if removed == 0 {
		return errorf(kindUsage, "no such key in %s", path)
	}
	return a.print(struct {
		Removed int `json:"removed"`
		Total   int `json:"total"`
	}{removed, total})
}

func (a *app) keysValidate(ctx context.Context, cmd *cli.Command) error {
	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	if len(cfg.Keys) == 0 {
		return errNoUsableKeys
	}
	base, err := baseURL(cmd.String("url"), cfg.URL)
	if err != nil {
		return err
	}
	timeout, err := timeoutOf(cmd)
	if err != nil {
		return err
	}
	checks, err := checkKeys(ctx, base, cfg.Keys, min(timeout, validateTimeout))
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errorf(kindNetwork, "interrupted, no keys were removed")
	}

	count := map[string]int{}
	var invalid []string
	for _, check := range checks {
		count[check.State]++
		if check.State == stateInvalid {
			invalid = append(invalid, check.value)
		}
	}
	removed, backup := 0, ""
	if len(invalid) > 0 && !cmd.Bool("dry-run") {
		// TronGrid may be wrong, and the keys may exist nowhere else.
		if backup, err = backupConfig(path); err != nil {
			return err
		}
		// Reads the config again: it may have changed during the check.
		if _, removed, _, err = removeKeys(cmd, invalid); err != nil {
			return err
		}
	}
	return a.print(struct {
		Valid   int        `json:"valid"`
		Invalid int        `json:"invalid"`
		Unknown int        `json:"unknown"`
		Removed int        `json:"removed"`
		Backup  string     `json:"backup,omitempty"`
		Keys    []keyCheck `json:"keys"`
	}{count[stateValid], count[stateInvalid], count[stateUnknown], removed, backup, checks})
}

// removeKeys deletes the keys from the config file.
func removeKeys(cmd *cli.Command, keys []string) (path string, removed, total int, err error) {
	path, cfg, err := config(cmd)
	if err != nil {
		return path, 0, 0, err
	}
	before := len(cfg.Keys)
	cfg.Keys = slices.DeleteFunc(cfg.Keys, func(key string) bool { return slices.Contains(keys, key) })
	if removed = before - len(cfg.Keys); removed > 0 {
		err = saveConfig(path, cfg)
	}
	return path, removed, len(cfg.Keys), err
}

func (a *app) print(v any) error {
	if err := json.MarshalWrite(a.stdout, v, jsontext.WithIndent("  ")); err != nil {
		return err
	}
	_, err := fmt.Fprintln(a.stdout)
	return err
}

// readData resolves the value of --data.
func (a *app) readData(value string) ([]byte, error) {
	data := []byte(value)
	var err error
	if name, isFile := strings.CutPrefix(value, "@"); value == "-" || value == "@-" {
		data, err = io.ReadAll(a.stdin)
	} else if isFile {
		data, err = os.ReadFile(name)
	}
	if err != nil {
		return nil, err
	}
	if !jsontext.Value(data).IsValid(lenient) {
		return nil, errorf(kindUsage, "--data is not valid JSON")
	}
	return data, nil
}

func newRequest(cmd *cli.Command, method string) (Request, error) {
	r := Request{Method: method, Path: cmd.Args().First()}
	if cmd.Args().Len() != 1 {
		return r, errorf(kindUsage, "expected exactly one PATH, got %d arguments", cmd.Args().Len())
	}
	for _, param := range cmd.StringSlice("query") {
		name, value, ok := strings.Cut(param, "=")
		if !ok || name == "" {
			return r, errorf(kindUsage, "query parameter must be NAME=VALUE, got %q", param)
		}
		if r.Query == nil {
			r.Query = url.Values{}
		}
		r.Query.Add(name, value)
	}
	return r, nil
}

func config(cmd *cli.Command) (string, Config, error) {
	path := cmd.String("config")
	if path == "" {
		var err error
		if path, err = defaultConfigPath(); err != nil {
			return "", Config{}, err
		}
	}
	cfg, err := loadConfig(path)
	return path, cfg, err
}

func client(cmd *cli.Command) (*Client, error) {
	_, cfg, err := config(cmd)
	if err != nil {
		return nil, err
	}
	base, err := baseURL(cmd.String("url"), cfg.URL)
	if err != nil {
		return nil, err
	}
	timeout, err := timeoutOf(cmd)
	if err != nil {
		return nil, err
	}
	if len(cfg.Keys) == 0 {
		return nil, errNoUsableKeys
	}
	return newClient(base, cfg.Keys, cfg.RPS, timeout), nil
}

func timeoutOf(cmd *cli.Command) (time.Duration, error) {
	timeout := cmd.Duration("timeout")
	if timeout <= 0 {
		return 0, errorf(kindUsage, "--timeout must be positive")
	}
	return timeout, nil
}
