// Package antigravity reports the Gemini plan quota of Antigravity.
//
// The reading comes from the CLI's own read-only slash command:
//
//	agy -p /usage --output-format json
//
// That renders the same quota groups the product shows and does not start a
// model turn. MyToken deliberately never calls Cloud Code's internal
// retrieveUserQuotaSummary endpoint, never reads or refreshes the OAuth login,
// and never impersonates the Antigravity hub client: Google has told third
// party tools that those calls can get the user's account flagged. The CLI is
// the official, supported surface.
package antigravity

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nerv-base/mytoken/internal/quota/plan"
	"github.com/nerv-base/mytoken/internal/sysproxy"
)

// ProviderID is the stable id used in settings keys and by the dashboard.
const ProviderID = "antigravity"

// DefaultPreflightEndpoint is the lightweight HTTPS endpoint checked before
// the CLI runs. It proves that Google is reachable (directly or through the
// system proxy) without touching any account API.
const DefaultPreflightEndpoint = "https://accounts.google.com/.well-known/openid-configuration"

const (
	// usagePrompt is a built-in read-only slash command; it performs no model
	// turn and consumes no quota.
	usagePrompt = "/usage"
	// maxOutputBytes bounds one CLI response.
	maxOutputBytes = 1 << 20
	// defaultPreflightTimeout bounds the reachability check.
	defaultPreflightTimeout = 3 * time.Second
)

var (
	// ErrLoginInProgress is returned when a login is already running.
	ErrLoginInProgress = errors.New("antigravity: login already in progress")
	// ErrNetworkUnreachable wraps a preflight failure: the CLI was not started
	// because Google could not be reached.
	ErrNetworkUnreachable = errors.New("antigravity: network unreachable")
)

// CommandFunc runs the agy CLI and returns stdout and stderr. It is injectable
// so tests never execute a real binary.
type CommandFunc func(ctx context.Context, binary string, args ...string) (stdout, stderr []byte, err error)

// Options configures a Provider. Every field is optional.
type Options struct {
	// Binary overrides the agy executable; defaults to "agy" found on PATH or
	// in the usual per-user install locations.
	Binary string
	// AgyDir overrides the agy CLI data directory used by Detect.
	AgyDir string
	// ID overrides the provider id; defaults to ProviderID. It must be a
	// lowercase plan id (letters, digits and dashes).
	ID string
	// Label is an instance label such as "T3", shown beside the account.
	Label string
	// ProfileHome is an isolated account home used for the child process
	// environment and the default AgyDir. Home still locates the binary.
	ProfileHome string
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Getenv and Home default to the process environment.
	Getenv func(string) string
	Home   string
	// GOOS and GOARCH override the platform used for managed binary lookup;
	// they default to runtime.GOOS and runtime.GOARCH.
	GOOS   string
	GOARCH string
	// ProbeAccount asks the CLI for the signed-in email after a successful
	// Fetch or Login. It is enabled automatically when Command is nil.
	ProbeAccount bool
	// LookPath locates a binary; defaults to exec.LookPath.
	LookPath func(string) (string, error)
	// Command runs the binary; defaults to exec.CommandContext.
	Command CommandFunc
	// Transport performs the preflight request; defaults to
	// plan.DefaultTransport(), which follows the system proxy.
	Transport plan.Transport
	// PreflightEndpoint overrides DefaultPreflightEndpoint; tests point it at
	// an httptest server.
	PreflightEndpoint string
	// PreflightTimeout bounds the preflight request; defaults to 3 seconds.
	PreflightTimeout time.Duration
	// InteractiveCommand runs the CLI for a user-initiated login, where the
	// browser may open; defaults to runInteractiveCommand.
	InteractiveCommand CommandFunc
}

// Provider reports Antigravity's Gemini quota through the agy CLI.
type Provider struct {
	id                 string
	label              string
	binary             string
	agyDir             string
	now                func() time.Time
	getenv             func(string) string
	lookPath           func(string) (string, error)
	command            CommandFunc
	interactiveCommand CommandFunc
	transport          plan.Transport
	preflightEndpoint  string
	preflightTimeout   time.Duration
	preflightEnabled   bool
	probeAccount       bool
	home               string
	profileHome        string
	goos               string
	goarch             string
	loginInProgress    atomic.Bool
	signedOut          atomic.Bool
	accountMu          sync.RWMutex
	account            string
}

// New returns the Antigravity provider.
func New(opts Options) *Provider {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	home := opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	profileHome := strings.TrimSpace(opts.ProfileHome)
	binary := strings.TrimSpace(opts.Binary)
	if binary == "" {
		binary = "agy"
	}
	agyDir := opts.AgyDir
	if agyDir == "" {
		if profileHome != "" {
			agyDir = filepath.Join(profileHome, ".gemini", "antigravity-cli")
		} else {
			agyDir = defaultAgyDir(home, getenv)
		}
	}
	id := strings.ToLower(strings.TrimSpace(opts.ID))
	if id == "" {
		id = ProviderID
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	endpoint := strings.TrimSpace(opts.PreflightEndpoint)
	if endpoint == "" {
		endpoint = DefaultPreflightEndpoint
	}
	timeout := opts.PreflightTimeout
	if timeout <= 0 {
		timeout = defaultPreflightTimeout
	}
	// Offline unit tests inject only Command; production and tests that inject
	// a transport or an endpoint run the real reachability check.
	preflightEnabled := opts.Command == nil || opts.Transport != nil || strings.TrimSpace(opts.PreflightEndpoint) != ""
	p := &Provider{
		id:                id,
		label:             strings.TrimSpace(opts.Label),
		binary:            binary,
		agyDir:            agyDir,
		now:               now,
		getenv:            getenv,
		lookPath:          lookPath,
		transport:         opts.Transport,
		preflightEndpoint: endpoint,
		preflightTimeout:  timeout,
		preflightEnabled:  preflightEnabled,
		probeAccount:      opts.Command == nil || opts.ProbeAccount,
		home:              home,
		profileHome:       profileHome,
		goos:              goos,
		goarch:            goarch,
	}
	if opts.Command == nil {
		p.command = p.runHeadless
	} else {
		p.command = opts.Command
	}
	if opts.InteractiveCommand == nil {
		p.interactiveCommand = p.runInteractive
	} else {
		p.interactiveCommand = opts.InteractiveCommand
	}
	return p
}

// ID implements plan.Provider.
func (p *Provider) ID() string { return p.id }

// DisplayName implements plan.Provider.
func (p *Provider) DisplayName() string { return "Antigravity" }

// Detect reports whether the agy CLI is installed and has been used on this
// machine. It is local and never runs the CLI.
func (p *Provider) Detect(context.Context) bool {
	if p.signedOut.Load() {
		return false
	}
	if _, ok := p.resolveBinary(); !ok {
		return false
	}
	fi, err := os.Stat(p.agyDir)
	return err == nil && fi.IsDir()
}

// Fetch runs the CLI's usage command and converts its output.
func (p *Provider) Fetch(ctx context.Context) (plan.Snapshot, error) {
	binary, ok := p.resolveBinary()
	if !ok {
		return plan.Snapshot{}, plan.NewError(plan.ReasonNoCredentials, nil)
	}
	if err := p.preflight(ctx); err != nil {
		return plan.Snapshot{}, err
	}
	stdout, stderr, err := p.command(ctx, binary, "-p", usagePrompt, "--output-format", "json")
	if err != nil {
		if ctx.Err() != nil {
			return plan.Snapshot{}, plan.NewError(plan.ReasonCanceled, err)
		}
		// A failed run often still prints a structured status on stdout; use it
		// when it names a cause.
		if _, parseErr := parseUsageOutput(stdout); parseErr != nil && !plan.IsReason(parseErr, plan.ReasonMalformed) {
			return plan.Snapshot{}, parseErr
		}
		return plan.Snapshot{}, classifyCommandError(stderr)
	}
	reply, err := parseUsageOutput(stdout)
	if err != nil {
		return plan.Snapshot{}, err
	}
	snap, err := p.snapshot(reply)
	if err != nil {
		return plan.Snapshot{}, err
	}
	p.signedOut.Store(false)
	if p.probeAccount {
		p.probeLoginStatus(ctx, binary)
	}
	snap.Account = p.AccountLabel()
	return snap, nil
}

// probeLoginStatus asks the CLI for the signed-in account. It is best-effort:
// a failure keeps the previous account label and never fails the quota read.
func (p *Provider) probeLoginStatus(ctx context.Context, binary string) {
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stdout, _, err := p.command(actx, binary, "login", "--status")
	if err != nil && len(strings.TrimSpace(string(stdout))) == 0 {
		return
	}
	if email := parseLoginStatus(stdout); email != "" {
		p.setAccount(email)
	}
}

// parseLoginStatus extracts the email from `agy login --status`, whose output
// reads "Signed in as user@example.com (Google OAuth).".
func parseLoginStatus(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		lower := strings.ToLower(line)
		idx := strings.Index(lower, "signed in as ")
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len("signed in as "):])
		if i := strings.IndexByte(rest, '('); i >= 0 {
			rest = rest[:i]
		}
		rest = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "."))
		if rest != "" {
			return rest
		}
	}
	return ""
}

func (p *Provider) setAccount(email string) {
	p.accountMu.Lock()
	p.account = strings.TrimSpace(email)
	p.accountMu.Unlock()
}

// preflight proves Google is reachable before the CLI runs. Without a proxy or
// connection, the CLI would otherwise open a browser and hang in the
// background.
func (p *Provider) preflight(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return plan.NewError(plan.ReasonCanceled, err)
	}
	if !p.preflightEnabled {
		return nil
	}
	timeout := p.preflightTimeout
	if timeout <= 0 {
		timeout = defaultPreflightTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tp := p.transport
	if tp == nil {
		tp = plan.DefaultTransport()
	}
	endpoint := p.preflightEndpoint
	if endpoint == "" {
		endpoint = DefaultPreflightEndpoint
	}
	if _, err := plan.DoJSON(pctx, tp, http.MethodGet, endpoint, nil, nil, 64<<10); err != nil {
		if ctx.Err() != nil {
			return plan.NewError(plan.ReasonCanceled, ctx.Err())
		}
		return fmt.Errorf("%w: %w", ErrNetworkUnreachable, plan.NewError(plan.ReasonNetwork, err))
	}
	return nil
}

// CanSignIn implements plan.AuthProvider.
func (p *Provider) CanSignIn(context.Context) bool {
	_, ok := p.resolveBinary()
	return ok
}

// SignedIn implements plan.AuthProvider.
func (p *Provider) SignedIn(ctx context.Context) bool { return p.Detect(ctx) }

// AccountLabel implements plan.AuthProvider.
func (p *Provider) AccountLabel() string {
	p.accountMu.RLock()
	email := p.account
	p.accountMu.RUnlock()
	email = strings.TrimSpace(email)
	label := strings.TrimSpace(p.label)
	switch {
	case label != "" && email != "":
		return label + " · " + email
	case email != "":
		return email
	default:
		return label
	}
}

// Login runs the CLI interactively once so its own sign-in flow can open a
// browser and persist the session. Background polling never does this.
func (p *Provider) Login(ctx context.Context) error {
	if !p.loginInProgress.CompareAndSwap(false, true) {
		return ErrLoginInProgress
	}
	defer p.loginInProgress.Store(false)
	binary, ok := p.resolveBinary()
	if !ok {
		return plan.NewError(plan.ReasonNoCredentials, nil)
	}
	if err := p.preflight(ctx); err != nil {
		return err
	}
	stdout, stderr, err := p.interactiveCommand(ctx, binary, "-p", usagePrompt, "--output-format", "json")
	if err != nil {
		if ctx.Err() != nil {
			return plan.NewError(plan.ReasonCanceled, err)
		}
		if _, parseErr := parseUsageOutput(stdout); parseErr != nil && !plan.IsReason(parseErr, plan.ReasonMalformed) {
			return parseErr
		}
		return classifyCommandError(stderr)
	}
	reply, err := parseUsageOutput(stdout)
	if err != nil {
		return err
	}
	if _, err := p.snapshot(reply); err != nil {
		return err
	}
	p.signedOut.Store(false)
	if p.probeAccount {
		p.probeLoginStatus(ctx, binary)
	}
	return nil
}

// Logout clears the CLI's stored session. A missing binary is a no-op.
func (p *Provider) Logout(ctx context.Context) error {
	binary, ok := p.resolveBinary()
	if !ok {
		return nil
	}
	_, stderr, err := p.command(ctx, binary, "logout")
	if err != nil {
		if ctx.Err() != nil {
			return plan.NewError(plan.ReasonCanceled, err)
		}
		return classifyCommandError(stderr)
	}
	p.signedOut.Store(true)
	p.setAccount("")
	return nil
}

// envWithoutAntigravity drops inherited ANTIGRAVITY_* variables so a process
// started from an Antigravity or Lody session cannot steer the CLI to another
// account.
func envWithoutAntigravity(base []string) []string {
	out := make([]string, 0, len(base))
	for _, entry := range base {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if strings.HasPrefix(strings.ToUpper(key), "ANTIGRAVITY_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func profileEnvOverrides(profileHome string) []string {
	profileHome = strings.TrimSpace(profileHome)
	if profileHome == "" {
		return nil
	}
	return []string{
		"HOME=" + profileHome,
		"USERPROFILE=" + profileHome,
		"GEMINI_CLI_HOME=" + filepath.Join(profileHome, ".gemini"),
	}
}

// headlessEnvFor builds the environment for background CLI runs: the system
// proxy is forwarded, every signal that could open a browser is disabled so a
// missing login is reported instead of popping a window, and profileHome
// isolates the account when set.
//
// Auto-update is disabled so the CLI's background updater subprocesses cannot
// spawn console windows while MyToken polls in the background. The CLI only
// honors the literal value "true" for AGY_CLI_DISABLE_AUTO_UPDATE.
//
// SSH_CONNECTION is deliberately not set: on Windows the CLI treats it as an
// SSH session and skips the system credential store (Windows Credential
// Manager), falling back to an interactive login prompt that hangs until the
// command times out.
func headlessEnvFor(profileHome string) []string {
	overrides := append(sysproxy.EnvFor(DefaultPreflightEndpoint),
		"NO_BROWSER=1", "BROWSER=false", "CI=1", "TERM=dumb", "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	overrides = append(overrides, profileEnvOverrides(profileHome)...)
	return sysproxy.MergeEnv(envWithoutAntigravity(os.Environ()), overrides)
}

// headlessEnv builds the environment for background CLI runs without an
// isolated profile.
func headlessEnv() []string { return headlessEnvFor("") }

// interactiveEnvFor builds the environment for a user-initiated login: the
// system proxy is forwarded, while browser launch remains allowed, and
// profileHome isolates the account when set.
func interactiveEnvFor(profileHome string) []string {
	overrides := append([]string(nil), sysproxy.EnvFor(DefaultPreflightEndpoint)...)
	overrides = append(overrides, profileEnvOverrides(profileHome)...)
	return sysproxy.MergeEnv(envWithoutAntigravity(os.Environ()), overrides)
}

// interactiveEnv builds the environment for a user-initiated login without an
// isolated profile.
func interactiveEnv() []string { return interactiveEnvFor("") }

func (p *Provider) headlessEnv() []string    { return headlessEnvFor(p.profileHome) }
func (p *Provider) interactiveEnv() []string { return interactiveEnvFor(p.profileHome) }

// runHeadless executes one bounded headless CLI command.
func (p *Provider) runHeadless(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return runCLI(ctx, binary, p.headlessEnv(), true, args...)
}

// runInteractive executes the CLI for a user-initiated login, where the
// browser may open.
func (p *Provider) runInteractive(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	return runCLI(ctx, binary, p.interactiveEnv(), false, args...)
}

func runCLI(ctx context.Context, binary string, env []string, headless bool, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = env
	if headless {
		cmd.Stdin = strings.NewReader("")
		hideConsoleWindow(cmd)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := []byte(stdout.String())
	if len(out) > maxOutputBytes {
		return nil, nil, fmt.Errorf("antigravity: output exceeds %d bytes", maxOutputBytes)
	}
	return out, []byte(stderr.String()), err
}

// resolveBinary finds agy on PATH, then in the directories its installer uses.
// A GUI app launched from Finder does not inherit the shell PATH, so the
// per-user locations matter.
func (p *Provider) resolveBinary() (string, bool) {
	if strings.ContainsRune(p.binary, os.PathSeparator) || strings.Contains(p.binary, "/") {
		if info, err := os.Stat(p.binary); err == nil && !info.IsDir() {
			return p.binary, true
		}
		return "", false
	}
	if path, err := p.lookPath(p.binary); err == nil && path != "" {
		return path, true
	}
	names := []string{p.binary}
	if filepath.Ext(p.binary) == "" {
		names = append(names, p.binary+".exe")
	}
	for _, dir := range p.binaryDirs() {
		for _, name := range names {
			candidate := filepath.Join(dir, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, true
			}
		}
	}
	return "", false
}

func (p *Provider) binaryDirs() []string {
	dirs := []string{
		filepath.Join(p.home, ".local", "bin"),
		filepath.Join(p.home, "bin"),
		"/usr/local/bin",
		"/opt/homebrew/bin",
	}
	plat, arch, ok := managedPlatform(p.goos, p.goarch)
	if !ok {
		return dirs
	}
	platform := plat + "-" + arch
	lodyBase := filepath.Join(p.home, ".lody", "agent-binaries", "antigravity")
	for _, ver := range lodyVersionDirs(lodyBase) {
		dirs = append(dirs, filepath.Join(lodyBase, ver, platform))
	}
	t3Home := strings.TrimSpace(p.getenv("T3CODE_HOME"))
	if t3Home == "" {
		t3Home = filepath.Join(p.home, ".t3")
	}
	t3Base := filepath.Join(t3Home, "tools", "antigravity-acp", platform)
	for _, ver := range t3VersionDirs(t3Base) {
		dirs = append(dirs, filepath.Join(t3Base, "versions", ver))
	}
	return dirs
}

// managedPlatform maps Go's OS/arch names to the directory names the managed
// agy installers use.
func managedPlatform(goos, goarch string) (string, string, bool) {
	var plat string
	switch strings.ToLower(goos) {
	case "darwin":
		plat = "darwin"
	case "windows":
		plat = "win32"
	case "linux":
		plat = "linux"
	default:
		return "", "", false
	}
	var arch string
	switch strings.ToLower(goarch) {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", "", false
	}
	return plat, arch, true
}

// t3VersionDirs returns the managed T3 Code release directories, preferring
// active.json's releaseId and falling back to the newest version directory.
func t3VersionDirs(base string) []string {
	versions := filepath.Join(base, "versions")
	raw, err := os.ReadFile(filepath.Join(base, "active.json"))
	if err == nil {
		var active struct {
			ReleaseID string `json:"releaseId"`
		}
		if json.Unmarshal(raw, &active) == nil {
			release := strings.TrimSpace(active.ReleaseID)
			if release != "" && release != "." && release != ".." && !strings.ContainsAny(release, `/\`) {
				if info, statErr := os.Stat(filepath.Join(versions, release)); statErr == nil && info.IsDir() {
					return []string{release}
				}
			}
		}
	}
	entries, err := os.ReadDir(versions)
	if err != nil {
		return nil
	}
	type candidate struct {
		name    string
		modTime time.Time
	}
	var found []candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		var mod time.Time
		if infoErr == nil {
			mod = info.ModTime()
		}
		found = append(found, candidate{name: entry.Name(), modTime: mod})
	}
	sort.SliceStable(found, func(i, j int) bool {
		if cmp := compareVersion(found[i].name, found[j].name); cmp != 0 {
			return cmp > 0
		}
		return found[i].modTime.After(found[j].modTime)
	})
	out := make([]string, len(found))
	for i, c := range found {
		out[i] = c.name
	}
	return out
}

// lodyVersionDirs returns the Lody managed agy versions, newest first.
func lodyVersionDirs(base string) []string {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.SliceStable(names, func(i, j int) bool {
		return compareVersion(names[i], names[j]) > 0
	})
	return names
}

// compareVersion compares dotted numeric version names; non-numeric segments
// fall back to string comparison. It returns -1, 0 or 1.
func compareVersion(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv string
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		an, aerr := strconv.Atoi(av)
		bn, berr := strconv.Atoi(bv)
		switch {
		case aerr == nil && berr == nil:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case av != bv:
			if av < bv {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Discover returns the single default Antigravity provider plus any extra
// account homes explicitly listed in MYTOKEN_ANTIGRAVITY_HOMES. It only
// inspects local directories and never runs the CLI.
func Discover(opts Options) []*Provider {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	home := opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}

	defaultOpts := opts
	defaultOpts.ID = ProviderID
	defaultOpts.Home = home
	defaultOpts.Getenv = getenv
	defaultP := New(defaultOpts)
	out := []*Provider{defaultP}

	seen := map[string]bool{normalizeDirKey(defaultP.agyDir, goos): true}
	add := func(p *Provider) {
		key := normalizeDirKey(p.agyDir, goos)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}

	// Custom account homes from the environment.
	rawHomes := getenv("MYTOKEN_ANTIGRAVITY_HOMES")
	if strings.TrimSpace(rawHomes) != "" {
		for _, entry := range filepath.SplitList(rawHomes) {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			clean := filepath.Clean(entry)
			var agyDir, profileHome string
			if filepath.Base(clean) == "antigravity-cli" {
				agyDir = clean
				profileHome = filepath.Dir(filepath.Dir(clean))
			} else {
				profileHome = clean
				agyDir = filepath.Join(clean, ".gemini", "antigravity-cli")
			}
			key := absOrClean(agyDir)
			homeOpts := opts
			homeOpts.Home = home
			homeOpts.Getenv = getenv
			homeOpts.ID = "antigravity-" + shortHash(key, 8)
			homeOpts.Label = profileLabel(profileHome, agyDir)
			homeOpts.ProfileHome = profileHome
			homeOpts.AgyDir = agyDir
			add(New(homeOpts))
		}
	}
	return out
}

func normalizeDirKey(path, goos string) string {
	clean := filepath.Clean(path)
	if strings.EqualFold(goos, "windows") {
		return strings.ToLower(clean)
	}
	return clean
}

func absOrClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

func profileLabel(profileHome, agyDir string) string {
	candidates := []string{filepath.Base(profileHome), filepath.Base(agyDir)}
	for _, c := range candidates {
		if c != "" && c != "." && c != string(filepath.Separator) && c != ".gemini" && c != "antigravity-cli" {
			return c
		}
	}
	// Walk up from the profile home when its basename is not a useful label.
	dir := profileHome
	for i := 0; i < 4; i++ {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
		base := filepath.Base(dir)
		if base != "" && base != "." && base != string(filepath.Separator) && base != ".gemini" && base != "antigravity-cli" {
			return base
		}
	}
	return filepath.Base(agyDir)
}

func shortHash(value string, n int) string {
	sum := sha1.Sum([]byte(value))
	encoded := hex.EncodeToString(sum[:])
	if n <= 0 {
		return ""
	}
	if n > len(encoded) {
		n = len(encoded)
	}
	return encoded[:n]
}

// classifyCommandError maps a failed CLI run to a sanitized quota reason. The
// CLI's stderr can contain a login URL, so it is inspected but never returned.
func classifyCommandError(stderr []byte) error {
	msg := strings.ToLower(string(stderr))
	if reason, ok := classifyAuthOrNetwork(msg); ok {
		return plan.NewError(reason, nil)
	}
	switch {
	case strings.Contains(msg, "rate limit"), strings.Contains(msg, "too many requests"):
		return plan.NewError(plan.ReasonRateLimited, nil)
	case strings.Contains(msg, "not supported"), strings.Contains(msg, "unsupported"):
		return plan.NewError(plan.ReasonUnsupported, nil)
	default:
		return plan.NewError(plan.ReasonSourceUnreadable, nil)
	}
}

// classifyAuthOrNetwork recognises login and connectivity wording shared by
// command stderr and structured status errors.
func classifyAuthOrNetwork(lower string) (plan.Reason, bool) {
	for _, keyword := range []string{
		"authentication", "log in", "login", "unauthorized", "sign in", "not authenticated", "browser",
	} {
		if strings.Contains(lower, keyword) {
			return plan.ReasonUnauthorized, true
		}
	}
	for _, keyword := range []string{
		"timeout", "timed out", "connection refused", "no such host", "eof", "network",
		"proxy", "tls", "dial tcp", "unreachable",
	} {
		if strings.Contains(lower, keyword) {
			return plan.ReasonNetwork, true
		}
	}
	return "", false
}

// cliEnvelope is the JSON shape of `agy -p /usage --output-format json`.
type cliEnvelope struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Error    string `json:"error"`
	Command  struct {
		Name string `json:"name"`
		Data *struct {
			Groups []cliGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type cliGroup struct {
	Name        string      `json:"name"`
	DisplayName string      `json:"display_name"`
	Buckets     []cliBucket `json:"buckets"`
}

type cliBucket struct {
	ID                string   `json:"id"`
	BucketID          string   `json:"bucket_id"`
	Name              string   `json:"name"`
	DisplayName       string   `json:"display_name"`
	Window            string   `json:"window"`
	ResetTime         string   `json:"reset_time"`
	RemainingFraction *float64 `json:"remaining_fraction"`
}

// parseUsageOutput accepts the structured command payload first and falls back
// to the text table, which is what older CLI builds print.
func parseUsageOutput(raw []byte) (*summaryReply, error) {
	var env cliEnvelope
	if err := json.Unmarshal(raw, &env); err == nil {
		if env.Status != "" && !strings.EqualFold(env.Status, "SUCCESS") {
			return nil, classifyStatusError(env.Error)
		}
		if env.Command.Data != nil && len(env.Command.Data.Groups) > 0 {
			return env.reply(), nil
		}
		if strings.TrimSpace(env.Response) != "" {
			if reply := parseUsageText(env.Response); reply != nil {
				return reply, nil
			}
		}
	}
	if reply := parseUsageText(string(raw)); reply != nil {
		return reply, nil
	}
	return nil, plan.NewError(plan.ReasonMalformed, nil)
}

func classifyStatusError(msg string) error {
	lower := strings.ToLower(msg)
	if reason, ok := classifyAuthOrNetwork(lower); ok {
		return plan.NewError(reason, nil)
	}
	switch {
	case strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"):
		return plan.NewError(plan.ReasonRateLimited, nil)
	case strings.Contains(lower, "unsupported"):
		return plan.NewError(plan.ReasonUnsupported, nil)
	default:
		return plan.NewError(plan.ReasonNoData, nil)
	}
}

// reply converts the CLI's group vocabulary into the shared reply shape.
func (env cliEnvelope) reply() *summaryReply {
	groups := make([]summaryGroup, 0, len(env.Command.Data.Groups))
	for _, g := range env.Command.Data.Groups {
		group := summaryGroup{DisplayName: firstNonEmpty(g.Name, g.DisplayName)}
		for _, b := range g.Buckets {
			group.Buckets = append(group.Buckets, summaryBucket{
				BucketID:          firstNonEmpty(b.ID, b.BucketID, b.Name),
				DisplayName:       firstNonEmpty(b.Name, b.DisplayName),
				Window:            b.Window,
				ResetTime:         b.ResetTime,
				RemainingFraction: b.RemainingFraction,
			})
		}
		groups = append(groups, group)
	}
	return &summaryReply{Groups: groups}
}

// parseUsageText reads the tab-separated table:
//
//	Gemini Models\tWeekly Limit Remaining\t75%\t2026-12-08T07:11:34Z
func parseUsageText(text string) *summaryReply {
	var groups []summaryGroup
	byName := make(map[string]*summaryGroup)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 4 {
			continue
		}
		groupName := strings.TrimSpace(fields[0])
		label := strings.TrimSpace(fields[1])
		percent := strings.TrimSpace(fields[2])
		reset := strings.TrimSpace(fields[3])
		if groupName == "" || label == "" || !strings.HasSuffix(percent, "%") {
			continue
		}
		remaining, err := strconv.ParseFloat(strings.TrimSuffix(percent, "%"), 64)
		if err != nil {
			continue
		}
		remaining /= 100
		group := byName[groupName]
		if group == nil {
			groups = append(groups, summaryGroup{DisplayName: groupName})
			group = &groups[len(groups)-1]
			byName[groupName] = group
		}
		group.Buckets = append(group.Buckets, summaryBucket{
			BucketID:          label,
			DisplayName:       label,
			Window:            windowFromLabel(label),
			ResetTime:         reset,
			RemainingFraction: &remaining,
		})
	}
	if len(groups) == 0 {
		return nil
	}
	return &summaryReply{Groups: groups}
}

func windowFromLabel(label string) string {
	lower := strings.ToLower(label)
	switch {
	case strings.Contains(lower, "weekly"), strings.Contains(lower, "week"):
		return "weekly"
	case strings.Contains(lower, "five hour"), strings.Contains(lower, "5-hour"), strings.Contains(lower, "5h"):
		return "5h"
	default:
		return ""
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// snapshot keeps only the Gemini group; the same response also carries the
// Claude and GPT group, which MyToken does not report under this provider.
func (p *Provider) snapshot(reply *summaryReply) (plan.Snapshot, error) {
	if reply == nil || len(reply.Groups) == 0 {
		return plan.Snapshot{}, plan.NewError(plan.ReasonNoData, nil)
	}
	var windows []plan.Window
	for _, group := range reply.Groups {
		if !strings.Contains(strings.ToLower(group.DisplayName), "gemini") {
			continue
		}
		for _, bucket := range group.Buckets {
			if w, ok := bucket.window(); ok {
				windows = append(windows, w)
			}
		}
	}
	if len(windows) == 0 {
		return plan.Snapshot{}, plan.NewError(plan.ReasonNoData, nil)
	}
	sort.SliceStable(windows, func(i, j int) bool {
		return windowRank(windows[i].Name) < windowRank(windows[j].Name)
	})
	return plan.Snapshot{
		Provider:  p.id,
		Plan:      "Gemini",
		Windows:   windows,
		FetchedAt: p.now().UTC(),
		Source:    plan.SourceAPI,
	}, nil
}

func windowRank(name string) int {
	switch name {
	case "5h":
		return 0
	case "week":
		return 1
	default:
		return 2
	}
}

type summaryReply struct {
	Groups []summaryGroup `json:"groups"`
}

type summaryGroup struct {
	DisplayName string          `json:"displayName"`
	Description string          `json:"description"`
	Buckets     []summaryBucket `json:"buckets"`
}

type summaryBucket struct {
	BucketID          string   `json:"bucketId"`
	DisplayName       string   `json:"displayName"`
	Window            string   `json:"window"`
	ResetTime         string   `json:"resetTime"`
	RemainingFraction *float64 `json:"remainingFraction"`
}

// window converts one percentage bucket. Buckets without a remaining fraction
// are skipped rather than shown as zero.
func (b summaryBucket) window() (plan.Window, bool) {
	if b.RemainingFraction == nil {
		return plan.Window{}, false
	}
	remaining := *b.RemainingFraction
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 1 {
		remaining = 1
	}
	name := bucketWindowName(b)
	if name == "" {
		return plan.Window{}, false
	}
	w := plan.Window{
		Name:        name,
		UsedPercent: (1 - remaining) * 100,
	}
	if at, ok := parseInstant(b.ResetTime); ok {
		w.ResetsAt = at
	}
	return w, true
}

func bucketWindowName(b summaryBucket) string {
	id := strings.ToLower(strings.TrimSpace(b.BucketID))
	switch {
	case strings.HasSuffix(id, "-5h"):
		return "5h"
	case strings.HasSuffix(id, "-weekly"), strings.HasSuffix(id, "-week"):
		return "week"
	}
	switch strings.ToLower(strings.TrimSpace(b.Window)) {
	case "5h", "five hour", "five-hour":
		return "5h"
	case "week", "weekly":
		return "week"
	}
	return strings.TrimSpace(b.BucketID)
}

func parseInstant(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func defaultAgyDir(home string, getenv func(string) string) string {
	return filepath.Join(geminiBase(home, getenv), "antigravity-cli")
}

func geminiBase(home string, getenv func(string) string) string {
	if base := strings.TrimSpace(getenv("GEMINI_CLI_HOME")); base != "" {
		return base
	}
	return filepath.Join(home, ".gemini")
}
