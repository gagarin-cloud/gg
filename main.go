// Command gg is the gagarin CLI.
//
// It is a thin wrapper over the API and holds no state of its own beyond an
// access token. Anything `gg` can do, the API can do — there is no second path.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

func main() {
	removeReplacedBinary()
	notice := startUpdateNotice(os.Args[1:])
	err := rootCmd().Execute()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gg: %v\n", err)
	}
	notice(os.Stderr)
	if err != nil {
		// A job's exit code is gg's, so a pipeline that ran `gg run` can
		// branch on it the way it would on the script itself. Everything else
		// that fails is a 1.
		var ee *exitError
		if errors.As(err, &ee) && ee.code != 0 {
			os.Exit(ee.code)
		}
		os.Exit(1)
	}
}

// exitError is an error that carries the process exit code gg should end
// with. Only `gg run` makes one: it is the one command whose failure is
// somebody else's program failing, and that program's code is the fact worth
// passing on.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// ---- API plumbing -------------------------------------------------------

// defaultAPI is where gg looks when nothing says otherwise. It is a constant
// rather than configuration because an agent that has never seen gagarin should
// be able to reach it without being told an address.
const defaultAPI = "https://api.gagarin.cloud"

func apiBase() string {
	if v := os.Getenv("GAGARIN_API"); v != "" {
		return strings.TrimRight(v, "/")
	}
	if creds, err := loadCredentials(); err == nil && creds.API != "" {
		return strings.TrimRight(creds.API, "/")
	}
	return defaultAPI
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"fix_hint"`
}

func (e apiError) Error() string {
	s := fmt.Sprintf("[%s] %s", e.Code, e.Message)
	if e.Hint != "" {
		s += "\n  hint: " + e.Hint
	}
	return s
}

func call(method, path string, body any, out any) error {
	base, token, err := resolveAuth()
	if err != nil {
		return err
	}
	return callToTimeout(base, token, method, path, body, out, 2*time.Minute)
}

// callSlow is call with a five-minute client, for the verbs that stream a
// database through the control plane — backup and restore. The server allows
// itself four minutes for those; the ordinary client would hang up first and
// report a timeout for work that was still succeeding.
func callSlow(method, path string, body any, out any) error {
	base, token, err := resolveAuth()
	if err != nil {
		return err
	}
	return callToTimeout(base, token, method, path, body, out, 5*time.Minute)
}

func callTo(base, token, method, path string, body any, out any) error {
	return callToTimeout(base, token, method, path, body, out, 2*time.Minute)
}

func callToTimeout(base, token, method, path string, body any, out any, timeout time.Duration) error {
	_, err := callStatusTo(base, token, method, path, body, out, timeout)
	return err
}

// callStatus is call for the one kind of endpoint whose answer depends on the
// status code rather than the body: `gg recipe update` is told 202 when the
// platform has images to copy first and 200 when it applied the update there
// and then, and the two bodies share no field that could say which.
func callStatus(method, path string, body any, out any) (int, error) {
	base, token, err := resolveAuth()
	if err != nil {
		return 0, err
	}
	return callStatusTo(base, token, method, path, body, out, 2*time.Minute)
}

// callPublic is call for an endpoint that answers anybody: reading a recipe.
// It sends the credential when there is one, so a signed-in caller is the same
// caller everywhere, and sends none rather than refusing when there is not —
// a deploy link is meant to be read before anybody has an account. Not being
// signed in is the only thing it forgives: a credential file that cannot be
// read is a problem to say, not a reason to quietly become somebody else.
func callPublic(method, path string, out any) error {
	base, token, err := resolveAuth()
	var signedOut errNotAuthenticated
	switch {
	case errors.As(err, &signedOut):
		base, token = apiBase(), ""
	case err != nil:
		return err
	}
	return callTo(base, token, method, path, nil, out)
}

// sortedKeys is a map's keys in order, for output that reads the same twice.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func callStatusTo(base, token, method, path string, body any, out any, timeout time.Duration) (int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	// Ask for JSON explicitly: some endpoints answer in prose by default,
	// because their usual reader is a language model rather than a program.
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", clientName())

	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, fmt.Errorf("cannot reach control plane at %s: %w", base, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		var wrap struct{ Error apiError }
		if json.Unmarshal(raw, &wrap) == nil && wrap.Error.Code != "" {
			return resp.StatusCode, wrap.Error
		}
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

// callYAML fetches something that is a file rather than a response — `gg eject`
// is the only such endpoint. Errors still arrive in the JSON envelope, so the
// failure path is shared with call() and only the success path differs.
func callYAML(method, path string) (string, error) {
	base, token, err := resolveAuth()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/yaml")
	req.Header.Set("User-Agent", clientName())

	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach control plane at %s: %w", base, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		var wrap struct{ Error apiError }
		if json.Unmarshal(raw, &wrap) == nil && wrap.Error.Code != "" {
			return "", wrap.Error
		}
		return "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	return string(raw), nil
}

// ---- commands -----------------------------------------------------------

func cmdInit(name string) error {
	name, err := parseProject(name)
	if err != nil {
		return err
	}
	p, err := createProject(name)
	if err != nil {
		return err
	}
	printCreated(p)
	return nil
}

// createProject is the one request that makes a project, shared by `gg init`
// and `gg recipe install`, which always installs into a project of its own.
func createProject(name string) (project, error) {
	var p project
	err := call("POST", "/v1/projects", map[string]string{"name": name}, &p)
	return p, err
}

// printCreated says what was made. The id is printed because it is not
// cosmetic: image paths and hostnames are built from it, so a human reading
// this output has seen the thing they will meet again in a URL.
func printCreated(p project) {
	fmt.Printf("project %s created (id %s)", p.Name, p.ID)
	if p.Cluster != "" {
		fmt.Printf(", runs in %s", p.Cluster)
	}
	fmt.Println()
}

// project is what the control plane calls a project. The name is the label a
// human chose and is unique only within one account; the id is generated, global,
// and what everything addressable is built from.
type project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
	// Cluster is where the project runs, e.g. fr-par-1. It is part of every
	// generated address, and it never changes. Empty from a server that predates it.
	Cluster string `json:"cluster"`
}

func cmdProjects() error {
	var out struct {
		Projects []project `json:"projects"`
	}
	if err := call("GET", "/v1/projects", nil, &out); err != nil {
		return err
	}
	if len(out.Projects) == 0 {
		fmt.Println("no projects yet; `gg init` creates one")
		return nil
	}
	// The id is not cosmetic: names are unique only within one account, so a
	// project somebody shared can carry the same name as your own — the id is
	// what tells them apart, and what image paths and hostnames are built from.
	for _, p := range out.Projects {
		role := p.Role
		if role == "owner" {
			role = "owner (pays for it)"
		}
		fmt.Printf("%-30s  %-10s  %-10s  %s\n", p.Name, p.ID, p.Cluster, role)
	}
	return nil
}

// resolveProject turns whatever the user typed — a name or an id — into the
// project itself. The API accepts either in a URL, but a push has to happen
// before anything is registered, and the registry path needs the id.
func resolveProject(ref string) (project, error) {
	var p project
	err := call("GET", "/v1/projects/"+ref, nil, &p)
	return p, err
}

type deployFlags struct {
	env map[string]string
	// A directory that survives a restart, and how big it may get. Set once, when
	// the service is created; gagarin refuses to change it on a later deploy,
	// because moving a volume abandons the data at the old path and resizing one
	// can destroy a filesystem.
	volumePath   string
	volumeSizeGB int
	// size is "s", "m" or "l" — what CPU and memory the service gets. Empty
	// means unchanged: a deploy that does not mention it keeps whatever the
	// service already has, and a new service gets the default. Absent and
	// "small" are different requests.
	size string
	// replicas is how many copies run: exactly two, or between one and five
	// as the cluster chooses from CPU. Unset means unchanged, for size's
	// reason: a redeploy that forgets --replicas must not take a service with
	// three copies down to one.
	replicas replicaRange
	// deps is edges to add to the dependency graph, and the one field here that
	// is not part of the artifact.
	//
	// It adds and never removes. Absent means "change nothing", which is what
	// makes it safe where the old --needs was not: that flag sent the whole set
	// and so a redeploy that forgot it withdrew a path, silently, because an
	// undeclared call hangs rather than failing. A union cannot be released by
	// omission.
	//
	// It exists for one shape that was otherwise two calls with a broken window
	// between them: deploying a service that needs a database before `gg deps`
	// has run starts a pod that cannot reach it and does not hold its
	// credentials. Withdrawing is still `gg deps rm`, wholesale, in one place.
	deps []string
}

// What is deliberately not here any more: --project, --name, --port, --needs and
// --public.
//
// The first three moved into the service reference, where they are visible in
// the command rather than derived from the directory it was run in. --needs
// moved out of a deploy entirely, to `gg deps` — it is a standing declaration
// about who may talk to whom, and it was replaced wholesale on every deploy, so
// a redeploy that failed to restate a dependency withdrew it. That does not
// break the caller; an undeclared call is dropped rather than refused, so it
// hangs. A capability you can lose by forgetting to mention it is the failure
// nobody sees.
//
// --deps is not that flag coming back, and the difference is the whole reason
// it was allowed: it unions onto the declared set instead of replacing it, so
// forgetting it changes nothing. The failure that killed --needs is not
// reachable from an add-only field.
//
// --public left last and for the sharpest version of the same reason. It handed
// out an address on the internet, and an address is not part of the artifact — it
// is a name people have, in a browser, a webhook, a colleague's bookmark. Carried
// on a deploy it could be withdrawn by being forgotten, and from outside that
// looks exactly like an outage nobody caused. `gg domain add` gives a service an
// address now, the same verb that attaches a name you own, and a deploy cannot
// touch either.
//
// --env stayed, and is still replaced wholesale, because env is genuinely part
// of the artifact: it is what this revision ran with, it is what a rollback
// restores, and `gg history` would mean less without it.

// envFlagVars holds the --env and --env-file destinations, which need
// post-processing once parsing is done: both feed one map, and precedence must
// not depend on the order the flags appeared in.
//
// Extracted from deployFlagVars when `gg resource add` grew --env for external
// resources. One copy of the precedence rule rather than two — the rule is
// "files in order, then flags over all of them", and two implementations of it
// would be two things to keep agreeing about a case nobody tests twice.
type envFlagVars struct {
	env      []string
	envFiles []string
}

// bindEnvFlags registers the pair on any command that takes an environment.
// usage differs between them — a deploy's env is the service's own, a resource's
// is what it publishes — so the text is the caller's to supply.
func bindEnvFlags(fs *pflag.FlagSet, envUsage, fileUsage string) *envFlagVars {
	v := &envFlagVars{}
	fs.StringArrayVar(&v.env, "env", nil, envUsage)
	fs.StringArrayVar(&v.envFiles, "env-file", nil, fileUsage)
	return v
}

// finish resolves the two into one map. Files first, in the order given, then
// --env flags over the top of all of them.
func (v *envFlagVars) finish() (map[string]string, error) {
	out := map[string]string{}
	for _, path := range v.envFiles {
		vals, err := parseEnvFile(path)
		if err != nil {
			return nil, err
		}
		for k, val := range vals {
			out[k] = val
		}
	}
	for _, kv := range v.env {
		k, val, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("--env expects K=V, got %q", kv)
		}
		out[k] = val
	}
	return out, nil
}

// deployFlagVars is the deploy-shaped flags plus that pair.
type deployFlagVars struct {
	f *deployFlags
	*envFlagVars
}

// bindDeployFlags registers the flags that describe a deployed service, on both
// `gg deploy` and `gg ship`, so the two cannot drift.
func bindDeployFlags(fs *pflag.FlagSet) *deployFlagVars {
	v := &deployFlagVars{
		f: &deployFlags{env: map[string]string{}},
		envFlagVars: bindEnvFlags(fs,
			"set an env var K=V (repeatable)",
			"read KEY=VALUE lines from a file (repeatable; later\nfiles win, --env flags win over all files)"),
	}
	fs.StringVar(&v.f.volumePath, "volume", "", "keep this directory across restarts, e.g.\n/var/lib/postgresql/data. Set once, at the first\ndeploy; a later deploy cannot move or resize it")
	fs.IntVar(&v.f.volumeSizeGB, "volume-size", 0, "how big the volume may get, in GB (default 10)")
	fs.StringVar(&v.f.size, "size", "", "how much CPU and memory: s (0.5 vCPU / 1 GB, shared),\n"+
		"m (1 vCPU / 2 GB, dedicated) or l (2 vCPU / 4 GB,\n"+
		"dedicated). Omit to keep the current size")
	// `N` for the same reason `NAME` is on --deps: it is the placeholder.
	fs.Var(&v.f.replicas, "replicas", "run `N` copies, or a range like 1-5 for the platform to\n"+
		"add and remove copies with CPU load. Each copy is billed\n"+
		"at the size's rate while it runs. Not for a service with\n"+
		"a volume. Omit to keep the current count")
	// Additive, and the help says so because a reader who used --needs will
	// assume it replaces. Declaring a dependency is also what hands this service
	// that resource's connection variables, which is worth saying here: it is
	// the reason to reach for this flag rather than deploy and connect after.
	// The backquoted word is not decoration: pflag's UnquoteUsage renders the
	// first one as the flag's value placeholder, so `NAME` is what makes this
	// print as "--deps NAME". Prose in backticks would be printed there instead.
	fs.StringArrayVar(&v.f.deps, "deps", nil, "also let this service reach `NAME`, and hold its\n"+
		"connection variables if NAME is a resource (repeatable).\n"+
		"Adds to what it already reaches and never removes;\n"+
		"use \"gg deps rm\" to withdraw one")
	return v
}

// finish resolves the environment and then the flags that only a deploy has.
func (v *deployFlagVars) finish() (*deployFlags, error) {
	env, err := v.envFlagVars.finish()
	if err != nil {
		return nil, err
	}
	v.f.env = env
	// The count itself was checked as it was parsed. This is the conflict
	// the flags alone can show, refused here for the reason dependency names
	// are, below: it should not wait behind a build to be told.
	if v.f.replicas.hi > 1 && v.f.volumePath != "" {
		return nil, fmt.Errorf("--replicas %s with --volume: a service with a volume runs one copy, because a volume can be mounted by one copy at a time", v.f.replicas.String())
	}
	// Dependency names are checked here rather than in deployImage, and the
	// difference is paid for by `gg ship`: this runs before the command body, so
	// a typo costs nothing, where a check inside deployImage would sit behind a
	// build and a push. The common mistake is spelling one as a reference —
	// `--deps shop/db` — and checkNames answers that in a line.
	if len(v.f.deps) > 0 {
		if err := checkNames(v.f.deps); err != nil {
			return nil, err
		}
	}
	return v.f, nil
}

// parseDeploy parses the deploy flags on their own, outside of cobra. It exists
// for tests: it defines the identical flag set newDeployCmd binds to its
// cobra.Command.
func parseDeploy(args []string) (*deployFlags, error) {
	fs := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	v := bindDeployFlags(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return v.finish()
}

// defaultPort is what a service listens on when the reference does not say.
//
// Kept, and kept at the conventional number, because most containers do listen
// here and restating it on every redeploy is noise. It is printed on every
// deploy rather than left implicit, so a service that is answering on the wrong
// port is visible in the output instead of only in a timeout.
const defaultPort = 8080

// cmdDeploy runs an image that is already in the project's registry space.
//
// It does one thing. It does not build, it does not push, and it does not touch
// the dependency graph, the domain or the volume of a service that already
// exists — all of those are declared elsewhere and outlive any one image.
func cmdDeploy(ref, image string, f *deployFlags) error {
	project, service, port, err := parseService(ref)
	if err != nil {
		return err
	}
	repo, tag, err := parseRepoTag(image, project)
	if err != nil {
		return err
	}
	target, err := resolveTarget(project, repo, tag)
	if err != nil {
		return err
	}
	return deployImage(project, service, port, target, f)
}

// deployImage is the registration itself, shared with `gg ship`.
func deployImage(project, service string, port int, t *registryTarget, f *deployFlags) error {
	if port == 0 {
		port = defaultPort
	}

	// gagarin pins by digest, and the server clears the pin when it is not sent.
	// A deploy no longer follows a push, so there is no push output to read one
	// out of — it is asked of the registry instead. A failure here is not fatal:
	// running by tag is what every other platform does, and refusing to deploy
	// over it would be worse than saying so.
	digest := t.digest
	if digest == "" {
		digest = imageDigest(t.ref)
	}

	fmt.Printf("→ recording %s as %s on port %d\n", t.short(), service, port)
	if digest == "" {
		fmt.Printf("  (no digest for that tag; %s will run by tag rather than pinned)\n", service)
	}

	body := map[string]any{
		"image":  t.ref,
		"digest": digest,
		"port":   port,
		"env":    f.env,
	}
	// Only sent when asked for. An absent volume and a volume of zero size are
	// different requests, and the control plane refuses the second.
	if f.volumePath != "" {
		body["volume_path"] = f.volumePath
		if f.volumeSizeGB > 0 {
			body["volume_size_gb"] = f.volumeSizeGB
		}
	}
	// Same rule: absent means "leave it alone", so an empty size is not sent at
	// all rather than sent as "".
	if f.size != "" {
		body["size"] = f.size
	}
	// The pair or nothing, by the same rule.
	if f.replicas.lo > 0 {
		body["min_replicas"] = f.replicas.lo
		body["max_replicas"] = f.replicas.hi
	}
	// Only when asked for, and for a sharper reason than the others: the server
	// unions what arrives here, so an empty list would be a no-op — but sending
	// one anyway would put a graph write in the audit trail of every deploy that
	// never mentioned the graph.
	if len(f.deps) > 0 {
		body["deps"] = f.deps
	}
	var svc struct {
		Name string `json:"name"`
	}
	path := fmt.Sprintf("/v1/projects/%s/services/%s", project, service)
	if err := call("PUT", path, body, &svc); err != nil {
		return err
	}

	// Submitted, not awaited.
	//
	// Every command here writes a demand and returns. Nothing blocks on the
	// cluster catching up, because the cluster catching up is not this command's
	// business — gagarin reconciles, and `gg status` is where you find out
	// whether it has. That is the same shape a domain already had: declare it,
	// and read who is holding it up.
	//
	// It also removes a claim gg was in no position to make. A deploy used to sit
	// on the status endpoint for ninety seconds and then announce a URL, which
	// read as "it works" — and for a private service it skipped even that and
	// said "is running" on the strength of the write having succeeded. The
	// control plane accepts any image inside the project's own space, existing or
	// not, so a typo deploys cleanly and sits in ImagePullBackOff. Saying nothing
	// about the running state is more honest than saying something unchecked, and
	// it is one fewer place for the answer to disagree with `gg status`.
	fmt.Printf("  %s\n", t.short())
	// What --deps did, said once and no more than the response establishes. The
	// edges are declared — the write returned 200 — but this endpoint answers
	// with the service row and no `injected` list, unlike `PUT .../needs`. So
	// the variables are pointed at rather than named: naming them from the
	// request would be gg inventing an answer the platform did not give it.
	if len(f.deps) > 0 {
		fmt.Printf("  reaching %s as well, and holding the connection variables of\n"+
			"  whichever of those are resources — `gg deps ls %s/%s` lists the edges\n",
			strings.Join(f.deps, " and "), project, service)
	}
	// Deliberately silent about where the service can be reached.
	//
	// A deploy no longer decides that — it cannot add an address and it cannot
	// take one away — so anything printed here would be this command repeating a
	// fact it did not establish and cannot check. `gg status` holds the addresses,
	// and one place saying it is better than two that can disagree.
	fmt.Printf("\ngagarin is converging on that. `gg status %s` says when it has,\nand where %s answers.\n", project, service)
	return nil
}

type statusResp struct {
	Project   string          `json:"project"`
	ProjectID string          `json:"project_id"`
	Cluster   string          `json:"cluster"`
	Services  []serviceStatus `json:"services"`
	Platform  platformState   `json:"platform"`
	// Notices is everything the reader is meant to be told before they read the
	// table: a suspended project, a reconciler that has stopped. One list
	// rather than a field per kind, because a second channel for "print this
	// first" is a second thing to remember to render, and the one added later
	// is the one that goes unrendered. Empty when there is nothing to say.
	Notices    []string   `json:"notices"`
	UsageToday usageToday `json:"usage_today"`
}

// platformState is what gagarin says about itself, as structured fact. The
// sentence a person reads arrives in Notices instead; this is the boolean
// anything else would branch on.
type platformState struct {
	Converging bool `json:"converging"`
}

// usageToday is the UTC day's accrued cost so far, folded server-side from the same
// billing log a real invoice will fold from — see the API's internal/api/usage.go.
// An estimate, not a bill: the minute a service is currently in is still
// running, so this total only grows across a single day.
//
// Micro-dollars — millionths — because the tariff is $0.0140 per running hour
// and bills per minute, so cents would round a minute of a service away to
// nothing. The server chose the unit for the same reason; this is the same
// integer it sent.
type usageToday struct {
	MicroUSD int64 `json:"micro_usd"`
}

// domainStatus is where a declared domain is in its handshake, and which of the
// two parties is holding it up. Both, because the state alone misleads:
// "waiting" reads as "the platform is working on it", and for half the states
// the platform can do nothing until a DNS record changes.
type domainStatus struct {
	// URL is the address in the form somebody can click; Domain is the bare
	// hostname, which is what a registrar and a certificate are about.
	URL    string `json:"url"`
	Domain string `json:"domain"`
	// Generated marks the address gagarin handed out, as against a name its owner
	// brought. Only one of the two can ever be waiting on somebody's registrar.
	Generated bool              `json:"generated"`
	State     string            `json:"state"`
	BlockedOn string            `json:"blocked_on"`
	Sentence  string            `json:"sentence"`
	DNS       map[string]string `json:"dns"`
	// RetryAt is when the next certificate order goes out, set only while a
	// refused one is being waited out ("retrying").
	RetryAt *time.Time `json:"retry_at"`
}

// Named rather than anonymous so the renderers in status.go can take one.
type serviceStatus struct {
	// Kind distinguishes a service from a resource. Absent from an older control
	// plane, which had only services.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Size is what CPU and memory this gets — "s", "m" or "l". Absent from an
	// older control plane, which had one envelope for everything.
	Size  string `json:"size"`
	Image string `json:"image"`
	Port  int    `json:"port"`
	// MinReplicas and MaxReplicas are how many copies it may run; equal for
	// a fixed count. Zero from an older control plane, which ran one.
	MinReplicas int `json:"min_replicas"`
	MaxReplicas int `json:"max_replicas"`
	// What this service is allowed to reach. Server-side truth: it is the same
	// list that decides whether the packets arrive, not a description of it.
	Needs        []string `json:"needs"`
	VolumePath   string   `json:"volume_path"`
	VolumeSizeGB int      `json:"volume_size_gb"`
	InSync       bool     `json:"in_sync"`
	// Schedule and TimeZone are a job's cron expression and the zone it is
	// read in; empty for anything that is not a scheduled job.
	Schedule string `json:"schedule"`
	TimeZone string `json:"time_zone"`
	// Domains is every address this service answers on — a name its owner brought
	// first, the one gagarin handed out last — and empty for a service that is not
	// on the internet.
	//
	// One list rather than a URL and a domain side by side. They are the same kind
	// of fact, and holding them apart is what put one in a column and the other in
	// a sub-row under it, as though a service could be reachable in two different
	// senses. "Public" is not a field either: it is whether this list is empty.
	//
	// Reported separately from InSync on purpose: a domain waiting on somebody's
	// registrar is not a cluster mismatch, and the platform cannot converge it.
	Domains  []domainStatus `json:"domains"`
	Sentence string         `json:"sentence"`
	Actual   struct {
		Exists bool `json:"exists"`
		// Ready counts pods of the revision that was asked for, not every
		// revision at once — so a redeploy whose new pod never starts reads as
		// 0 rather than borrowing the readiness of the pod it is replacing.
		Ready   int32 `json:"ready_replicas"`
		Desired int32 `json:"desired_replicas"`
		// Superseded is how many pods of an older revision are still serving.
		// Non-zero means the service is up but is not the version asked for.
		Superseded int32 `json:"superseded_replicas"`
		// Stalled is Kubernetes' own verdict that this stopped being a rollout
		// in progress and became one that failed. It is what lets a service
		// that is genuinely still starting be told apart from one that is never
		// going to start — a replica count alone cannot do that, and without it
		// every deploy reads as broken for its first few seconds.
		Stalled bool   `json:"stalled"`
		Message string `json:"message"`
		// Run is what a job's latest run did, and nil for anything that is
		// not a job. Ready and Desired are zero for one: nothing is meant to
		// stay up.
		Run *runState `json:"run"`
		// Schedule is a scheduled job's next firing; nil for anything else.
		Schedule *scheduleState `json:"schedule"`
	} `json:"actual"`
	// Restore is the restore this resource was created to hold, and nil for
	// anything made another way. The platform carries a restore out after
	// answering the request for it, so this is where its outcome is read.
	Restore *restoreState `json:"restore"`
	// Extensions are a postgres's extensions, sorted, as the platform created
	// them — not what app made by hand with its own CREATE EXTENSION, which
	// is its own business. Omitted for anything that has none.
	Extensions []string `json:"extensions"`
}

// restoreState is one resource's restore as status reports it.
type restoreState struct {
	Backup   string `json:"backup"`
	State    string `json:"state"` // pending, done or failed
	Attempts int    `json:"attempts"`
	Error    string `json:"error"`
}

// scheduleState is what the cluster says about a scheduled job's schedule.
type scheduleState struct {
	NextAt          *time.Time `json:"next_at"`
	LastScheduledAt *time.Time `json:"last_scheduled_at"`
	Suspended       bool       `json:"suspended"`
}

// runState is one run of a job, as the control plane reports it.
type runState struct {
	// Revision is the deploy this run belongs to — the number `gg run`
	// printed, and what it waits on.
	Revision int `json:"revision"`
	// Phase is pending, running, done, failed or suspended.
	Phase string `json:"phase"`
	// ExitCode is what the process returned, once it has; nil for a run the
	// platform stopped rather than one that stopped itself.
	ExitCode *int `json:"exit_code"`
	// StartedAt is when the run was picked up — about when it was submitted,
	// so it includes waiting for a machine and pulling the image.
	StartedAt *time.Time `json:"started_at"`
	// ContainerStartedAt is when its process began, nil until it has. It is
	// where the run's bill starts, and so where its duration does.
	ContainerStartedAt *time.Time `json:"container_started_at"`
	FinishedAt         *time.Time `json:"finished_at"`
	// Expired is a scheduled job's firing that its time to live has removed
	// from the cluster; the rest is the platform's record of how it went.
	Expired bool `json:"expired"`
}

func cmdStatus(ref string) error {
	project, err := parseProject(ref)
	if err != nil {
		return err
	}

	var st statusResp
	if err := call("GET", "/v1/projects/"+project+"/status", nil, &st); err != nil {
		return err
	}
	printStatusTable(st)
	return nil
}

// ---- sharing ------------------------------------------------------------
//
// A project has one owner — the account that pays for it — and any number of
// editors and viewers. Sharing is one-sided because access is a gift: you grant
// it, and it is simply waiting for them. Ownership is the bill, so it does not
// work that way — see `gg transfer` below, which offers rather than assigns.

func cmdShare(ref, email, role string) error {
	if role == "" {
		role = "editor"
	}
	project, err := parseProject(ref)
	if err != nil {
		return err
	}

	if err := call("PUT", "/v1/projects/"+project+"/members",
		map[string]string{"email": email, "role": role}, nil); err != nil {
		return err
	}
	what := "can read " + project
	if role == "editor" {
		what = "can deploy to and manage " + project + " (but not delete it)"
	}
	fmt.Printf("%s %s\n", email, what)
	return nil
}

func cmdUnshare(ref, email string) error {
	project, err := parseProject(ref)
	if err != nil {
		return err
	}
	if err := call("DELETE", "/v1/projects/"+project+"/members/"+url.PathEscape(email), nil, nil); err != nil {
		return err
	}
	fmt.Printf("%s can no longer reach %s\n", email, project)
	return nil
}

type roster struct {
	Owner   string `json:"owner"`
	Members []struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	} `json:"members"`
	Offer *struct {
		To        string `json:"to"`
		Name      string `json:"name"`
		OfferedBy string `json:"offered_by"`
	} `json:"offer"`
}

func cmdMembers(ref string) error {
	project, err := parseProject(ref)
	if err != nil {
		return err
	}
	var out roster
	if err := call("GET", "/v1/projects/"+project+"/members", nil, &out); err != nil {
		return err
	}
	fmt.Printf("%-32s owner (pays for it)\n", out.Owner)
	for _, m := range out.Members {
		fmt.Printf("%-32s %s\n", m.Email, m.Role)
	}
	// A pending handover is printed with the roster rather than behind a second
	// command: the list answers "who can reach this", and "who is about to start
	// paying for it" is the same question a day later.
	if out.Offer != nil {
		fmt.Printf("\n%-32s offered ownership, not yet accepted\n", out.Offer.To)
		if out.Offer.Name != "" {
			fmt.Printf("%-32s it would be called %q in their account\n", "", out.Offer.Name)
		}
		fmt.Printf("%-32s withdraw with: gg transfer %s --withdraw\n", "", ref)
	}
	return nil
}

// ---- handing a project over ---------------------------------------------
//
// The one thing `gg share` cannot do. Access is a gift and ownership is a bill,
// so this offers rather than assigns: nothing changes until the other account
// presses a button in its own inbox and agrees to start paying.

func cmdTransfer(ref, email, as string) error {
	project, err := parseProject(ref)
	if err != nil {
		return err
	}
	var out struct {
		Next string `json:"next"`
	}
	if err := call("POST", "/v1/projects/"+project+"/transfer",
		map[string]string{"email": email, "name": as}, &out); err != nil {
		return err
	}
	fmt.Printf("offered %s to %s\n", project, email)
	fmt.Println(out.Next)
	fmt.Println("nothing has changed yet; `gg members " + ref + "` shows the offer standing")
	return nil
}

func cmdTransferWithdraw(ref string) error {
	project, err := parseProject(ref)
	if err != nil {
		return err
	}
	if err := call("DELETE", "/v1/projects/"+project+"/transfer", nil, nil); err != nil {
		return err
	}
	fmt.Printf("the offer on %s is withdrawn; that link no longer works\n", project)
	return nil
}

// cmdDestroy destroys a project, or one thing inside it.
//
// Which of the two depends only on the shape of what was typed: `shop` is the
// project, `shop/db` is something in it. There used to be --service and
// --resource flags here, because a database and a container are deleted through
// different endpoints and the caller had to say which they meant — with the
// server refusing a wrong guess, which was better than succeeding but still put
// the guess on the caller.
//
// It is not a guess now. `gg status` already reports what kind each name is, so
// the kind is looked up and the right endpoint called. One extra read before an
// irreversible act is a good trade, and it turns "you called a database a
// service" into a question nobody has to answer.
func cmdDestroy(ref string) error {
	if !strings.Contains(ref, "/") {
		project, err := parseProject(ref)
		if err != nil {
			return err
		}
		if err := call("DELETE", "/v1/projects/"+project, nil, nil); err != nil {
			return err
		}
		fmt.Printf("project %s destroyed\n", project)
		return nil
	}

	project, name, _, err := parseService(ref)
	if err != nil {
		return err
	}
	kind, err := kindOf(project, name)
	if err != nil {
		return err
	}
	if kind == kindResource {
		path := fmt.Sprintf("/v1/projects/%s/resources/%s", project, name)
		if err := call("DELETE", path, nil, nil); err != nil {
			return err
		}
		fmt.Printf("resource %s destroyed, and everything in it\n", name)
		return nil
	}
	// A job is deleted down the service path — same row, same endpoint — and
	// reported as the job it is.
	path := fmt.Sprintf("/v1/projects/%s/services/%s", project, name)
	if err := call("DELETE", path, nil, nil); err != nil {
		return err
	}
	fmt.Printf("%s %s destroyed\n", kind, name)
	return nil
}

// The three things a name in a project can be. A resource is provisioned — a
// database, a cache — and a service is an image somebody built. A job is an
// image too, and it is deleted down the service path, but it is not a service
// in anything a human is told: "job probe destroyed" is what happened.
const (
	kindService  = "service"
	kindResource = "resource"
	kindJob      = "job"
)

// kindOf asks the platform what a name is. An older control plane does not
// report a kind at all, and a service is the right thing to assume there: it is
// what the field's absence meant before resources existed.
func kindOf(project, name string) (string, error) {
	var st statusResp
	if err := call("GET", "/v1/projects/"+project+"/status", nil, &st); err != nil {
		return "", err
	}
	for _, s := range st.Services {
		if s.Name != name {
			continue
		}
		// A resource is the prefixed kind and nothing else. This used to read
		// "anything that is not a container", which was true for exactly as
		// long as a resource was the only other thing a row could be — and
		// then jobs arrived, and `gg destroy shop/probe` on a job called the
		// resource endpoint and was refused for being a job. The prefix is the
		// property; the list of everything else is not.
		switch {
		case isResourceKind(s.Kind):
			return kindResource, nil
		case isJobKind(s.Kind):
			return kindJob, nil
		}
		return kindService, nil
	}
	return "", fmt.Errorf("%s has no service or resource called %s\n  hint: gg status %s lists them", project, name, project)
}

func cmdRegistryLogin() error {
	// Only the client: a login writes a credential and does not need the daemon.
	if err := dockerReady(false); err != nil {
		return err
	}
	registry := os.Getenv("GAGARIN_REGISTRY")
	if registry == "" {
		var who struct {
			Registry string `json:"registry"`
		}
		if err := call("GET", "/v1/whoami", nil, &who); err != nil {
			return err
		}
		registry = who.Registry
	}
	if registry == "" {
		return fmt.Errorf("no image registry: the control plane did not report one and GAGARIN_REGISTRY is not set")
	}
	host := strings.SplitN(registry, "/", 2)[0]

	// The gagarin credential IS the registry credential.
	//
	// This used to shell out to `yc iam create-token` and log in as `iam`, which
	// meant pushing required the user's own Yandex Cloud account — so it worked
	// for exactly one person, and not at all for anybody who signed up with an
	// email address. gagarin runs its own registry now and gagarind is its auth
	// realm: docker presents this credential, the token server exchanges it for a
	// short-lived token scoped to the projects this account can reach, and
	// nothing in the path knows what a Yandex is.
	//
	// There used to be a special case here that skipped login for a localhost
	// registry, on the grounds that the dev harness had no accounts in it. It
	// does now — it runs the same registry with the same auth — so the special
	// case described a configuration that no longer exists.
	_, secret, err := resolveAuth()
	if err != nil {
		return err
	}

	// The username is not an identity: gagarin authenticates the password alone.
	// docker requires one anyway, and a constant reads better than a blank.
	cmd := exec.Command("docker", "login", "--username", "gagarin", "--password-stdin", host)
	cmd.Stdin = strings.NewReader(secret)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker login to %s failed: %w\n  hint: if it says the credential is not valid, run `gg login`", host, err)
	}
	fmt.Printf("docker logged in to %s\n", host)
	return nil
}

// ---- shell helpers ------------------------------------------------------

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func runCapture(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

// parseEnvFile reads a plain KEY=VALUE file.
//
// This is deliberately not a manifest and must never become one: the file may
// carry values, never structure. It cannot name services, set ports, or say what
// is public, so it cannot describe a deployment — only supply data to one. There
// is no variable interpolation, because substitution syntax is a mechanism and
// gagarin rations mechanisms.
//
// Its errors name the file and the line and never what is on it. These files
// hold credentials — an external's key, a recipe's inputs — and the line a
// parser cannot read is as likely as any other to be the key itself, pasted
// without its name. An error is printed into a terminal, a CI log and an
// agent's transcript; the line number is enough to find it.
func parseEnvFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("env file %s: %w", path, err)
	}
	out := map[string]string{}
	for n, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s line %d: expected KEY=VALUE, and the line has no =", path, n+1)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("%s line %d: empty key", path, n+1)
		}
		if !validEnvKey(key) {
			return nil, fmt.Errorf("%s line %d: what comes before = is not a valid environment variable name: letters, digits and _, not starting with a digit", path, n+1)
		}
		out[key] = unquote(strings.TrimSpace(val))
	}
	return out, nil
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validEnvKey(k string) bool { return envKeyRe.MatchString(k) }

// unquote strips one layer of matching quotes. Inside double quotes, the usual
// escapes are honoured; inside single quotes the value is taken literally.
func unquote(v string) string {
	if len(v) < 2 {
		return v
	}
	switch {
	case v[0] == '\'' && v[len(v)-1] == '\'':
		return v[1 : len(v)-1]
	case v[0] == '"' && v[len(v)-1] == '"':
		inner := v[1 : len(v)-1]
		inner = strings.ReplaceAll(inner, `\n`, "\n")
		inner = strings.ReplaceAll(inner, `\t`, "\t")
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		return strings.ReplaceAll(inner, `\\`, `\`)
	}
	return v
}

var digestRe = regexp.MustCompile(`digest:\s*(sha256:[0-9a-f]{64})`)

func parseDigest(pushOutput string) string {
	if m := digestRe.FindStringSubmatch(pushOutput); m != nil {
		return m[1]
	}
	return ""
}

// replicaRange is --replicas: "N" is exactly N copies, "N-M" a range the
// platform scales within. Zero is unset, and a deploy without it sends
// nothing. A flag value rather than a string parsed later, so there is one
// copy of the setting and a typo fails before a build. The ceiling is the
// platform's to say, and it does, naming it; this refuses only what could
// never be a count.
type replicaRange struct{ lo, hi int }

func (r *replicaRange) Set(s string) error {
	bad := fmt.Errorf("--replicas %q: give a count like 2, or a range like 1-5", s)
	a, b, isRange := strings.Cut(strings.TrimSpace(s), "-")
	lo, ok := count(a)
	hi, okHi := lo, true
	if isRange {
		hi, okHi = count(b)
	}
	if !ok || !okHi {
		return bad
	}
	if lo < 1 {
		return fmt.Errorf("--replicas %q: a service runs at least one copy", s)
	}
	if hi < lo {
		return fmt.Errorf("--replicas %q: the smaller number goes first, like %d-%d", s, hi, lo)
	}
	r.lo, r.hi = lo, hi
	return nil
}

func (r *replicaRange) String() string {
	if r.lo == 0 {
		return ""
	}
	return replicasLabel(r.lo, r.hi)
}

func (r *replicaRange) Type() string { return "N" }

// count is a whole number written in digits only: strconv.Atoi would take
// "+2", and "1--5" would read as one to minus five.
func count(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}
