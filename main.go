package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/term"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "provider" { // started as a provider plugin
		if err := serveProvider(os.Args[2], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "mcp-http" { // the bridge to an MCP server's URL
		if err := serveMCPHTTP(os.Args[2], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "plugin" {
		if err := pluginCommand(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	warn := func(s string) { fmt.Fprintln(os.Stderr, "warning:", s) }
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	set, err := loadSettings(home, cwd, warn)
	if err != nil {
		return err
	}
	for k, v := range set.Env { // what is already in the environment wins
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}

	prompt := flag.String("p", "", "run one prompt and exit")
	provider := flag.String("provider", env("OMEGA_PROVIDER", cmp.Or(set.Provider, "anthropic")), "anthropic, openai, openrouter, manual, or one a plugin adds")
	model := flag.String("model", os.Getenv("OMEGA_MODEL"), "model name")
	plugins := flag.String("plugins", env("OMEGA_PLUGINS", cmp.Or(set.Plugins, filepath.Join(home, ".omega", "plugins"))), "plugin folder")
	effort := flag.String("effort", env("OMEGA_EFFORT", set.Effort), "reasoning effort: low, medium, high, xhigh or max")
	resume := flag.String("resume", "", "session file to continue")
	system := flag.String("system", set.System, "file to use as the system prompt")
	maxSteps := flag.Int("max-steps", cmp.Or(set.MaxSteps, 50), "model calls allowed per prompt")
	unsafe := flag.Bool("unsafe", false, "run plugins without the sandbox, with your full user rights")
	planMode := flag.Bool("plan", false, "start in plan mode: look and plan, change nothing")
	plain := flag.Bool("plain", set.Plain, "line-by-line interface instead of the full screen one")
	budgetDefault := set.Budget
	if v := os.Getenv("OMEGA_BUDGET"); v != "" {
		if budgetDefault, err = strconv.ParseFloat(v, 64); err != nil {
			return fmt.Errorf("OMEGA_BUDGET must be a number of dollars, not %q", v)
		}
	}
	budget := flag.Float64("budget", budgetDefault, "dollars one prompt may cost, 0 for no limit (also OMEGA_BUDGET)")
	var headers headerFlag
	flag.Var(&headers, "header", `extra HTTP header for model requests, "Name: value" (repeatable; also OMEGA_HEADERS)`)
	flag.Parse()
	// The model in the settings only fits the provider set there.
	if *model == "" && *provider == cmp.Or(set.Provider, "anthropic") {
		*model = set.Model
	}
	if extraHeaders, err = parseHeaders(set.Headers, os.Getenv("OMEGA_HEADERS"), headers); err != nil {
		return err
	}
	state := filepath.Join(home, ".omega")
	sessions := sessionDir(state, cwd)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		return err
	}
	// A sandbox can only show folders that are there when it starts.
	if err := os.MkdirAll(worktreeRoot(state), 0o700); err != nil {
		return err
	}
	if err := install(state, "sdk", warn); err != nil {
		return err
	}
	if *plugins == filepath.Join(state, "plugins") {
		if err := install(state, "plugins", warn); err != nil {
			return err
		}
	}
	if *system != "" { // read by the prompt plugin
		path, err := filepath.Abs(*system)
		if err == nil {
			_, err = os.ReadFile(path)
		}
		if err != nil {
			return err
		}
		os.Setenv("OMEGA_SYSTEM_FILE", path)
	}
	path := *resume
	if path == "" {
		path = newSessionPath(sessions)
	} else if _, err := os.Stat(path); err != nil {
		return err
	}
	sess, err := OpenSession(path)
	if err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	// Without someone at the terminal there is nobody to ask: untrusted
	// project plugins stay off, and an untrusted guard stops the run.
	added := addedRoots(home, cwd)
	interactive := *prompt == "" && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	for i, r := range added {
		if r.trustFile == "" {
			continue
		}
		if !interactive {
			added[i].strict = true
		} else if err := reviewPlugins(r, in, os.Stdout); err != nil {
			return err
		}
	}
	// The standard plugins are opt-in. A folder of your own, given with
	// -plugins, is loaded whole.
	overrides, choices := map[string]bool{}, filepath.Join(state, "projects.json")
	var optional map[string]bool
	notice := ""
	if *plugins == filepath.Join(state, "plugins") {
		all, err := pluginChoices(choices)
		if err != nil {
			return err
		}
		optional = optionalPlugins()
		overrides = startingPlugins(optional, all[cwd], *provider)
		if len(all[cwd]) == 0 {
			notice = optInNotice
		}
	}
	// Only a flag turns the sandbox off: no file a project holds can.
	if os.Geteuid() == 0 {
		return errors.New("omega does not run as root")
	}
	if *unsafe {
		notice = strings.TrimSpace(unsafeNotice + "\n" + notice)
	} else if box, err = newSandbox(home, cwd, *plugins); err != nil {
		return err
	}
	host, err := loadPlugins(context.Background(), *plugins, state, overrides, warn, added...)
	if err != nil {
		return err
	}
	a := &Agent{Host: host, MaxSteps: *maxSteps, Budget: *budget, Session: sess,
		Say:    func(s string) { fmt.Println("\n" + clean(s)) },
		Status: func(s string) { fmt.Fprintln(os.Stderr, "  · "+clean(s)) },
	}
	a.Ask, a.Question = asker(in, a.Allow), questioner(in)
	midLine := false // streamed text has not been ended with a newline yet
	a.Delta = func(s string) {
		switch {
		case s == "":
			fmt.Println()
		case !midLine:
			fmt.Print("\n" + clean(s))
		default:
			fmt.Print(clean(s))
		}
		midLine = s != ""
	}
	defer func() { a.Host.Stop() }()
	defer a.StopTasks("") // before the plugins they use
	a.SetPlan(*planMode)

	app := &App{Agent: a, added: added, pluginDir: *plugins, stateDir: state, sessionDir: sessions, overrides: overrides,
		optional: optional, choices: choices, project: cwd, notice: notice}
	app.Model = &remoteModel{host: app.host, effort: *effort}
	a.Provider, a.Window = app.Model, app.window()
	if err := app.use(context.Background(), *provider, *model); err != nil {
		return err
	}
	if host.Prompts() == "" {
		warn("no plugin provides a system prompt")
	}

	turn := func(text string) error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return a.Run(ctx, text)
	}
	full := !*plain && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	if notice != "" && (*prompt != "" || !full) {
		fmt.Fprintln(os.Stderr, notice)
	}
	if *prompt != "" {
		err := turn(*prompt)
		if a.Running() > 0 {
			warn("stopped the background tasks, as omega is exiting")
		}
		return err
	}

	if full {
		return runTUI(app)
	}

	fmt.Printf("omega | %s/%s | %d plugins, %d tools | /help\n", app.Model.provider, app.Model.model, len(app.host().Plugins), len(app.host().Tools))
	for {
		fmt.Print("\n> ")
		line, err := in.ReadString('\n')
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "/"):
			res := app.Command(context.Background(), line)
			if res.Quit {
				return nil
			}
			fmt.Println(clean(res.Out))
		default:
			if err := turn(line); errors.Is(err, context.Canceled) {
				fmt.Println("\n(stopped)")
			} else if err != nil {
				fmt.Println("\nerror:", err)
			}
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

const unsafeNotice = "UNSAFE: no sandbox. Plugins and the commands they run have your full user rights."

func isTerminal(f *os.File) bool { return term.IsTerminal(f.Fd()) }

// asker prompts on the terminal. No answer (EOF) means no.
func asker(in *bufio.Reader, allow func(string)) func(string, string, json.RawMessage) bool {
	return func(tool, reason string, input json.RawMessage) bool {
		if plan := planText(tool, input); plan != "" {
			fmt.Printf("\n%s\n\n  Approve this plan and start work? [y]es / [n]o: ", clean(plan))
			line, _ := in.ReadString('\n')
			answer := strings.ToLower(strings.TrimSpace(line))
			return answer == "y" || answer == "yes"
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, input, "    ", "  ") != nil {
			return false
		}
		fmt.Printf("\n  %s wants to run (%s):\n    %s\n  Allow? [y]es / [n]o / [a]lways %s this session: ", tool, clean(reason), clean(pretty.String()), tool)
		line, err := in.ReadString('\n')
		if err != nil {
			fmt.Println("no")
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		case "a", "always":
			allow(tool)
			return true
		}
		return false
	}
}

// questioner asks on the terminal. No answer (EOF) is none.
func questioner(in *bufio.Reader) func(Question) (string, bool) {
	return func(q Question) (string, bool) {
		fmt.Printf("\n  %s\n", q.Text)
		for i, o := range q.Options {
			fmt.Printf("    %d. %s\n", i+1, o)
		}
		how := "a number"
		if q.Multiple {
			how = "numbers"
		}
		fmt.Printf("  Type %s, or your own answer: ", how)
		line, err := in.ReadString('\n')
		if line = strings.TrimSpace(line); line == "" {
			if err != nil {
				fmt.Println()
			}
			return "", false
		}
		return picked(q, line), true
	}
}

// clean drops control characters, so model or tool text cannot redraw the
// terminal and disguise what you are approving.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 32 && r != '\n' && r != '\t') || (r >= 127 && r < 160) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, s)
}

func besideBinary(name string) string {
	exe, err := os.Executable()
	if err != nil {
		return name
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return filepath.Join(filepath.Dir(exe), name)
}
