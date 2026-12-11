package main

// What the table looks like.
//
// Untested until the URL column came out, and that change is exactly the kind
// that regresses silently: alignment is computed from content, so one long
// hostname in the wrong place deforms every other row and nothing fails.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// capture runs f with stdout redirected, because printStatusTable writes rather
// than returns. Worth the plumbing: the thing being asserted is the text.
func capture(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = prev }()

	done := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		done <- b.String()
	}()
	f()
	_ = w.Close()
	return <-done
}

func svc(name string, domains ...domainStatus) serviceStatus {
	s := serviceStatus{
		Name: name, Image: "reg/p/" + name + ":1", Port: 8080,
		InSync: true, Domains: domains,
	}
	s.Actual.Exists, s.Actual.Ready, s.Actual.Desired = true, 1, 1
	return s
}

func generated(url string) domainStatus {
	return domainStatus{URL: url, Domain: strings.TrimPrefix(url, "https://"),
		Generated: true, State: "ok"}
}

// A private service says nothing about addresses at all. There is no "— private"
// placeholder any more: privacy is the absence of an address, and a column of
// dashes was noise on every project that has one.
func TestAPrivateServiceGetsNoAddressLine(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("worker")}})
	})
	if strings.Contains(out, "└") {
		t.Errorf("a private service was given an address line:\n%s", out)
	}
	if strings.Contains(out, "URL") {
		t.Errorf("the URL column is back:\n%s", out)
	}
	if strings.Contains(out, "private") {
		t.Errorf("privacy is the absence of an address, not a word in a cell:\n%s", out)
	}
}

// The order is the point: a name somebody owns comes first, because it is the one
// that can be waiting on them. The generated address is last, because it works.
func TestAddressesHangUnderTheirServiceInOrder(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{
				svc("api"),
				svc("web",
					domainStatus{URL: "https://feed.gagarin.cloud", Domain: "feed.gagarin.cloud", State: "ok"},
					generated("https://web-9v3juxz0.fr-par-1.apps.gagarin.cloud"),
				),
			}})
	})
	lines := strings.Split(out, "\n")
	var idx []int
	for i, l := range lines {
		if strings.Contains(l, "└") {
			idx = append(idx, i)
		}
	}
	if len(idx) != 2 {
		t.Fatalf("expected two address lines, got %d:\n%s", len(idx), out)
	}
	if !strings.Contains(lines[idx[0]], "https://feed.gagarin.cloud") {
		t.Errorf("the custom name is not first:\n%s", out)
	}
	if !strings.Contains(lines[idx[1]], "web-9v3juxz0") {
		t.Errorf("the generated address is not last:\n%s", out)
	}
	// Under web, not under api — they must follow the service they belong to.
	web := -1
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "●") && strings.Contains(l, " web ") {
			web = i
		}
	}
	if web < 0 || idx[0] != web+1 {
		t.Errorf("addresses did not follow their service:\n%s", out)
	}
}

// A finished address says nothing but its own name. The full dot already means
// "nobody has to do anything", and a column of "ok" next to it is the sort of
// thing that trains people to stop reading the column.
func TestAFinishedAddressCarriesNoStateText(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web", generated("https://web-9v3juxz0.fr-par-1.apps.gagarin.cloud"))}})
	})
	for _, l := range strings.Split(out, "\n") {
		if !strings.Contains(l, "└") {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(l), "●") {
			t.Errorf("a finished address is not marked done: %q", l)
		}
		if strings.Contains(l, "ok") {
			t.Errorf("a finished address printed a state: %q", l)
		}
	}
}

// And a drifting one says who is holding it up, which is the part a reader acts
// on. Without this the open dot would be a puzzle rather than an instruction.
func TestADriftingAddressSaysWhoIsHoldingItUp(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web",
				domainStatus{URL: "https://shop.example.com", Domain: "shop.example.com",
					State: "waiting_dns", BlockedOn: "you"},
			)}})
	})
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "└") {
			line = l
		}
	}
	if !strings.HasPrefix(strings.TrimSpace(line), "○") {
		t.Errorf("a drifting address is marked as done: %q", line)
	}
	if !strings.Contains(line, "waiting for DNS (you)") {
		t.Errorf("the line does not say who is holding it up: %q", line)
	}
}

// A record that is right while a resolver catches up is nobody's to act on, and
// the line must not tell the owner it is theirs: the tempting reaction to a
// domain that still does not work is to go and change a correct record.
func TestACachedAddressBlamesNobody(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web",
				domainStatus{URL: "https://shop.example.com", Domain: "shop.example.com",
					State: "dns_cached"},
			)}})
	})
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "└") {
			line = l
		}
	}
	if !strings.Contains(line, "waiting for cache revalidation") {
		t.Errorf("the line does not say a cache is being waited on: %q", line)
	}
	if strings.Contains(line, "(you)") {
		t.Errorf("a cached address is blamed on its owner: %q", line)
	}
}

// A refused certificate is ours, and on a timer that can run to hours: the
// line says so and says when, where "issuing" would promise under a minute.
func TestARefusedCertificateSaysWhenItRetries(t *testing.T) {
	at := time.Now().Add(9*time.Minute + 30*time.Second)
	line := func(d domainStatus) string {
		out := capture(t, func() {
			printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
				Services: []serviceStatus{svc("web", d)}})
		})
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, "└") {
				return l
			}
		}
		return ""
	}
	d := domainStatus{URL: "https://shop.example.com", Domain: "shop.example.com",
		State: "retrying", BlockedOn: "gagarin", RetryAt: &at}
	if got := line(d); !strings.Contains(got, "certificate refused, retrying in 10m (us)") {
		t.Errorf("the line does not say when the certificate is tried again: %q", got)
	}
	if got := line(d); !strings.HasPrefix(strings.TrimSpace(got), "○") {
		t.Errorf("a refused certificate is marked as done: %q", got)
	}
	past := time.Now().Add(-time.Minute)
	d.RetryAt = &past
	if got := line(d); !strings.Contains(got, "certificate refused, retrying (us)") {
		t.Errorf("a retry already due still counts down: %q", got)
	}
}

// The regression the sub-row shape exists to prevent: an address is not a cell,
// so a long hostname must not stretch the columns the services line up in.
func TestALongAddressDoesNotStretchTheTable(t *testing.T) {
	short := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web"), svc("api")}})
	})
	long := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{
				svc("web", generated("https://web-9v3juxz0.this-is-a-very-long-base-domain.example.com")),
				svc("api"),
			}})
	})
	row := func(out string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "●") && strings.Contains(l, " api ") {
				return l
			}
		}
		return ""
	}
	if row(short) == "" {
		t.Fatalf("could not find the api row:\n%s", short)
	}
	if row(short) != row(long) {
		t.Errorf("an address changed the layout of an unrelated service:\n%q\n%q",
			row(short), row(long))
	}
}

// The pricing page prices in integer micro-dollars, and so does the meter
// watching it — a float here would silently disagree with the invoice.
func TestUsageTodayIsIntegerMicroDollarsNotAFloat(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services:   []serviceStatus{svc("web")},
			UsageToday: usageToday{MicroUSD: 12_050_000}})
	})
	if !strings.Contains(out, "$12.0500 today so far (UTC)") {
		t.Errorf("expected today's usage on screen:\n%s", out)
	}
}

// One running hour is $0.0140, and that has to be legible. Two decimal places
// would print "$0.01"; the first forty-two minutes would print "$0.00".
func TestUsageTodayStaysLegibleBelowACent(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services:   []serviceStatus{svc("web")},
			UsageToday: usageToday{MicroUSD: 14_000}})
	})
	if !strings.Contains(out, "$0.0140 today so far (UTC)") {
		t.Errorf("an hour of one service should read as $0.0140:\n%s", out)
	}
}

// The regression that arrived with the readiness probe. InSync is false for
// any service with fewer ready pods than it asked for, and it used to be
// tested first — so once readiness meant something, every ordinary deploy
// spent its first seconds telling the user their service had failed. A status
// display that cries wolf on the happy path is one whose alarms get ignored.
func TestAServiceThatIsStillStartingIsNotCalledFailing(t *testing.T) {
	s := svc("web")
	s.InSync = false
	s.Actual.Ready, s.Actual.Desired = 0, 1
	s.Actual.Stalled = false
	s.Actual.Message = "the container is running but nothing is listening on port 8080 yet"

	if got := state(s); got != "starting" {
		t.Errorf("a deploy in flight reported as %q", got)
	}
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{s}})
	})
	if !strings.Contains(out, "◐ starting") {
		t.Errorf("the legend did not say starting:\n%s", out)
	}
	if strings.Contains(out, "failing") {
		t.Errorf("a service that is merely starting was called failing:\n%s", out)
	}
	// And the reason is still on screen, because why a deploy is taking its
	// time is the most useful sentence there while it is taking its time.
	if !strings.Contains(out, "nothing is listening on port 8080") {
		t.Errorf("the cluster's own reason was withheld while starting:\n%s", out)
	}
}

// Once Kubernetes has stopped calling it a rollout in progress, waiting will
// not help and the display should stop implying it might.
func TestAStalledRolloutIsCalledFailing(t *testing.T) {
	s := svc("web")
	s.InSync = false
	s.Actual.Ready, s.Actual.Desired = 0, 1
	s.Actual.Stalled = true
	s.Actual.Message = "the container is running but nothing is listening on port 8080"

	if got := state(s); got != "failing" {
		t.Errorf("a rollout Kubernetes gave up on reported as %q", got)
	}
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{s}})
	})
	if !strings.Contains(out, "○ failing") {
		t.Errorf("a stalled rollout was not called failing:\n%s", out)
	}
	if !strings.Contains(out, "○ web: the container is running") {
		t.Errorf("the reason was not printed:\n%s", out)
	}
}

// Nothing in the cluster at all is a failure whatever the numbers say.
func TestAServiceWithNoDeploymentIsFailing(t *testing.T) {
	s := svc("web")
	s.Actual.Exists = false
	if got := state(s); got != "failing" {
		t.Errorf("a service with nothing in the cluster reported as %q", got)
	}
}

// A settled service is still just running, or the reordering above has made
// the common case wrong to fix the rare one.
func TestASettledServiceIsRunning(t *testing.T) {
	if got := state(svc("web")); got != "running" {
		t.Errorf("a healthy service reported as %q", got)
	}
}

// The two days in August when both CRON triggers were PAUSED and nothing said
// so. The table is live cluster state and stays true throughout — what stops
// being true is that anything is closing the gap between it and what was asked
// for, which is why this prints above the table rather than beneath it.
func TestASilentReconcilerIsSaidBeforeTheTable(t *testing.T) {
	st := statusResp{Project: "shop", ProjectID: "9v3juxz0",
		Services: []serviceStatus{svc("web")}}
	st.Notices = []string{"the reconciler last ran 2 days ago, so the cluster may have drifted from what you asked for"}

	out := capture(t, func() { printStatusTable(st) })

	if !strings.Contains(out, "2 days ago") {
		t.Errorf("the platform said it had stopped converging and the CLI did not repeat it:\n%s", out)
	}
	warn := strings.Index(out, "2 days ago")
	table := strings.Index(out, "SERVICE")
	if warn > table {
		t.Errorf("the warning printed after the table it changes the reading of:\n%s", out)
	}
}

// Silence when healthy. A line reporting "everything is fine" on every run is
// one people stop reading, and it would then be unread in exactly the way that
// caused this.
func TestAHealthyPlatformAddsNoLine(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web")}})
	})
	if strings.Contains(out, "!") {
		t.Errorf("a healthy platform printed a warning line:\n%s", out)
	}
}

// A suspended project is stopped, not perpetually starting. Zero replicas looks
// identical to "on its way" to every other test in this function, and a table
// that says a stopped service is starting is one that will be watched for a
// change that is never coming.
func TestASuspendedProjectReadsAsStoppedWithAReason(t *testing.T) {
	s := svc("web")
	s.InSync = false
	s.Actual.Ready, s.Actual.Desired = 0, 0

	if got := state(s); got != "stopped" {
		t.Errorf("a service with nothing meant to be running reported as %q", got)
	}
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{s},
			Notices:  []string{"this project is suspended and nothing is running: relaying mail"}})
	})
	if !strings.Contains(out, "◌ stopped") {
		t.Errorf("the legend did not offer a stopped state:\n%s", out)
	}
	if !strings.Contains(out, "relaying mail") {
		t.Errorf("a table of zeroes was printed with no reason for them:\n%s", out)
	}
	if strings.Contains(out, "starting") {
		t.Errorf("a stopped service was called starting:\n%s", out)
	}
}

// --- externals in the table ------------------------------------------------

func external(name string) serviceStatus {
	return serviceStatus{Name: name, Kind: "resource:external"}
}

// The row an external gets. Without the state case it reads "failing" forever —
// there is no Deployment, so Actual.Exists is false — and a reader goes looking
// for a pod that was never meant to exist.
func TestAnExternalDoesNotReadAsFailing(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{
			Project: "shop", ProjectID: "p1",
			Services: []serviceStatus{svc("web"), external("openai")},
		})
	})
	if !strings.Contains(out, "\u25c6") {
		t.Errorf("an external needs a mark from outside the pod-state set:\n%s", out)
	}
	if strings.Contains(out, "\u25cb failing") {
		t.Errorf("an external is being reported as a failure:\n%s", out)
	}
	// The pod-shaped columns say "not applicable" rather than zero: a 0 port
	// invites somebody to go looking for a listener.
	if strings.Contains(out, "0/0") {
		t.Errorf("an external was given a readiness count:\n%s", out)
	}
	// And it gets no second row restating the prefix: `OPENAI_*` under a row
	// named `openai` is the name again in capitals, once per external, and the
	// names it actually publishes are a `gg resource secrets --names` away.
	if strings.Contains(out, "publishes") {
		t.Errorf("the table still carries the derived-prefix line:\n%s", out)
	}
}

// The legend explains only what is on screen, and for an external it says what
// the thing is rather than how it is — plus the one clause that stops the table
// implying a guarantee it does not make.
func TestTheExternalLegendSaysItGrantsNoEgress(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{
			Project: "shop", ProjectID: "p1",
			Services: []serviceStatus{external("openai")},
		})
	})
	if !strings.Contains(out, "\u25c6 external") {
		t.Errorf("no legend entry for the external mark:\n%s", out)
	}
	if !strings.Contains(out, "not egress") {
		t.Errorf("the legend lets the table imply an egress guarantee:\n%s", out)
	}
}

// And it is absent when nothing on screen is one.
func TestNoExternalLegendWithoutAnExternal(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{
			Project: "shop", ProjectID: "p1",
			Services: []serviceStatus{svc("web")},
		})
	})
	if strings.Contains(out, "\u25c6") {
		t.Errorf("a legend explained a symbol that is not on screen:\n%s", out)
	}
}

func TestExternalStateAndKindLabel(t *testing.T) {
	if got := state(external("openai")); got != "external" {
		t.Errorf("state = %q, want external", got)
	}
	if got := kindLabel("resource:external"); got != "external" {
		t.Errorf("kindLabel = %q, want external", got)
	}
	if !isExternalKind("resource:external") {
		t.Error("resource:external is not recognised as one")
	}
	for _, kind := range []string{"resource:postgres", "", "external"} {
		if isExternalKind(kind) {
			t.Errorf("%q was taken for an external", kind)
		}
	}
	// Still a resource, so the KIND column appears for a project holding one.
	if !isResourceKind("resource:external") {
		t.Error("an external must still count as a resource for the KIND column")
	}
}

// An edge to an external and an edge to a database do not mean the same thing —
// one is enforced by a NetworkPolicy, the other is a note about who holds a key
// — so the cell that lists them has to distinguish them. Otherwise a reader
// concludes the graph guarantees the same thing about both.
func TestAnEdgeToAnExternalIsMarked(t *testing.T) {
	bot := svc("bot")
	bot.Needs = []string{"openai", "pg"}
	out := capture(t, func() {
		printStatusTable(statusResp{
			Project: "shop", ProjectID: "p1",
			Services: []serviceStatus{bot, external("openai"),
				{Name: "pg", Kind: "resource:postgres"}},
		})
	})
	if !strings.Contains(out, "openai◆") {
		t.Errorf("an edge to an external is indistinguishable from an enforced one:\n%s", out)
	}
	if strings.Contains(out, "pg◆") {
		t.Errorf("an edge to a database was marked as inventory:\n%s", out)
	}
}

// A postgres's extensions are under its row, and nothing is under a row that
// has none — a line reading "extensions:" with nothing after it on every
// database would be noise that trains the eye to skip the line that matters.
func TestStatusShowsAPostgresExtensions(t *testing.T) {
	pg := serviceStatus{Name: "pg", Kind: "resource:postgres", Image: "postgres:17.11-1",
		Port: 5432, Size: "m", InSync: true, Extensions: []string{"postgis", "vector"}}
	pg.Actual.Exists, pg.Actual.Ready, pg.Actual.Desired = true, 1, 1
	bare := pg
	bare.Name, bare.Extensions = "plain", nil
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "p1",
			Services: []serviceStatus{pg, bare}})
	})
	if !strings.Contains(out, "└ extensions: postgis, vector") {
		t.Errorf("the extensions are not under the postgres:\n%s", out)
	}
	if strings.Count(out, "extensions") != 1 {
		t.Errorf("a postgres with none got an extensions line too:\n%s", out)
	}
	// Under its own row, not somewhere in the table.
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.Contains(l, "extensions:") && (i == 0 || !strings.Contains(lines[i-1], " pg ")) {
			t.Errorf("the line is not directly under pg's row:\n%s", out)
		}
	}
}

// --- jobs ---------------------------------------------------------------------

func jobRow(name, phase string, rev int) serviceStatus {
	s := serviceStatus{Kind: "job", Name: name, Image: "reg/p/" + name + ":1", Size: "s", InSync: true}
	s.Actual.Exists = true
	s.Actual.Run = &runState{Revision: rev, Phase: phase}
	return s
}

// A finished job is not "running" and not "failing": it is done, and the
// table has to have a word for that or every completed migration reads as a
// fault. The KIND column appears for it, the port is a dash, and READY says
// how the run stands.
func TestAFinishedJobReadsAsDone(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web"), jobRow("migrate", "done", 3)}})
	})
	for _, want := range []string{
		"KIND", "✓  migrate  job", "done", "✓  └ run 3 finished", ", exit 0", "✓ done",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "○") {
		t.Errorf("a finished job was marked as failing:\n%s", out)
	}
}

// A failed run is failing, and the cluster's own sentence about it is printed
// under the table like any other failure — that sentence is the exit code.
func TestAFailedJobSaysWhy(t *testing.T) {
	failed := jobRow("migrate", "failed", 4)
	failed.Actual.Message = "the container exited with code 2"
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{failed}})
	})
	for _, want := range []string{"○  migrate", "failed", "○  └ run 4 failed: the container exited with code 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "○ migrate:") {
		t.Errorf("the run's reason was printed twice:\n%s", out)
	}
}

// The line under a job's row carries the facts a person wants about a run:
// when, how long, and how it ended.
func TestTheRunLineSaysWhenAndHowLong(t *testing.T) {
	now := time.Now()
	started := now.Add(-5 * time.Minute)
	finished := now.Add(-4 * time.Minute)
	code := 3
	done := jobRow("migrate", "done", 3)
	done.Actual.Run.StartedAt, done.Actual.Run.FinishedAt = &started, &finished
	if got, want := runLine(done), "✓  └ run 3 finished 4m ago, took 60s, exit 0"; got != want {
		t.Errorf("done: got %q, want %q", got, want)
	}
	failed := jobRow("migrate", "failed", 4)
	failed.Actual.Run.StartedAt, failed.Actual.Run.FinishedAt, failed.Actual.Run.ExitCode = &started, &finished, &code
	failed.Actual.Message = "the container exited with code 3"
	if got, want := runLine(failed), "○  └ run 4 failed 4m ago after 60s, exit 3: the container exited with code 3"; got != want {
		t.Errorf("failed: got %q, want %q", got, want)
	}
	running := jobRow("migrate", "running", 5)
	running.Actual.Run.StartedAt = &started
	if got := runLine(running); !strings.HasPrefix(got, "●  └ run 5 running for 5 min") {
		t.Errorf("running: got %q", got)
	}
	// A run that waited for a machine took the time its container ran, which
	// is what it was billed for — not the time since it was submitted.
	ran := now.Add(-4*time.Minute - 30*time.Second)
	waited := jobRow("render", "done", 7)
	waited.Actual.Run.StartedAt, waited.Actual.Run.ContainerStartedAt, waited.Actual.Run.FinishedAt = &started, &ran, &finished
	if got, want := runLine(waited), "✓  └ run 7 finished 4m ago, took 30s, exit 0"; got != want {
		t.Errorf("waited: got %q, want %q", got, want)
	}
	since := now.Add(-3 * time.Minute)
	running.Actual.Run.ContainerStartedAt = &since
	if got := runLine(running); !strings.HasPrefix(got, "●  └ run 5 running for 3 min") {
		t.Errorf("running from the container: got %q", got)
	}
	pending := jobRow("migrate", "pending", 6)
	pending.Actual.Message = "ImagePullBackOff"
	if got, want := runLine(pending), "◐  └ run 6 pending: ImagePullBackOff"; got != want {
		t.Errorf("pending: got %q, want %q", got, want)
	}
}

func TestJobStates(t *testing.T) {
	for phase, want := range map[string]string{
		"pending": "starting", "running": "running", "done": "done",
		"failed": "failing", "suspended": "stopped",
	} {
		if got := state(jobRow("j", phase, 1)); got != want {
			t.Errorf("phase %s: state %q, want %q", phase, got, want)
		}
	}
	none := jobRow("j", "", 0)
	none.Actual.Exists, none.Actual.Run = false, nil
	if got := state(none); got != "failing" {
		t.Errorf("a job with no run in the cluster: state %q, want failing", got)
	}
	if got := runPhase(none); got != "—" {
		t.Errorf("runPhase with no run: %q", got)
	}
	if got, want := runLine(none), "○  └ no run in the cluster"; got != want {
		t.Errorf("runLine with no run: got %q, want %q", got, want)
	}
	if got := kindLabel("job"); got != "job" {
		t.Errorf("kindLabel(job) = %q", got)
	}
}

// A job whose asked-for run is not the run in the cluster must not read as
// done. Re-running the same image is the ordinary case, so the previous run's
// tick over a run that never started is the exact wrong answer.
func TestAJobWithDriftDoesNotReadAsDone(t *testing.T) {
	drifting := jobRow("migrate", "done", 3)
	drifting.InSync = false
	if got := state(drifting); got != "starting" {
		t.Errorf("state %q, want starting", got)
	}
	if got, want := runLine(drifting),
		"◐  └ waiting for the run that was asked for; run 3 is what is in the cluster"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The done legend only appears when something on screen is done.
func TestNoDoneLegendWithoutAJob(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{svc("web")}})
	})
	if strings.Contains(out, "✓ done") {
		t.Errorf("legend mentions a state nothing is in:\n%s", out)
	}
}

// A restore under way or failed shows under its resource; a finished one, or
// none, adds nothing.
func TestRestoreLine(t *testing.T) {
	for _, tc := range []struct {
		r    *restoreState
		want string
	}{
		{nil, ""},
		{&restoreState{State: "done"}, ""},
		{&restoreState{State: "pending", Backup: "p1/db/x.dump"}, "◐  └ restoring from p1/db/x.dump"},
		{&restoreState{State: "pending", Backup: "p1/db/x.dump", Attempts: 1, Error: "stream reset"},
			"◐  └ restoring from p1/db/x.dump (try 2; the last one hit: stream reset)"},
		{&restoreState{State: "failed", Error: "db2 holds 3 tables"}, "○  └ restore failed: db2 holds 3 tables"},
	} {
		if got := restoreLine(serviceStatus{Restore: tc.r}); got != tc.want {
			t.Errorf("restoreLine(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
}

// A bucket has no Deployment either, and without a case of its own it would
// read "failing" forever — the bug the external case above was written for,
// arriving through a second type.
func TestABucketIsNotReportedAsFailing(t *testing.T) {
	bucket := serviceStatus{Name: "files", Kind: "resource:s3"}
	if got := state(bucket); got != "inert" {
		t.Fatalf("state = %q, want inert", got)
	}
	web := svc("web")
	web.Needs = []string{"files"}
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "p1", Services: []serviceStatus{web, bucket}})
	})
	if strings.Contains(out, "\u25cb failing") {
		t.Errorf("a bucket is being reported as a failure:\n%s", out)
	}
	if !strings.Contains(out, "files\u25c7") {
		t.Errorf("an edge to a bucket is indistinguishable from an enforced one:\n%s", out)
	}
	if !strings.Contains(out, "\u25c7 bucket") {
		t.Errorf("no legend entry for the bucket mark:\n%s", out)
	}
	if runsNothing(serviceStatus{Kind: "resource:postgres", Image: "postgres:17-alpine"}) {
		t.Error("a postgres was taken for a row that runs nothing")
	}
}

// A resource's mount path is where the platform put its disk, which nobody
// using it can act on, so the table gives a resource its size alone. A
// service's path is the deployer's own choice and stays.
func TestAResourceVolumeShowsItsSizeNotItsMountPath(t *testing.T) {
	db := svc("pg")
	db.Kind = "resource:postgres"
	db.VolumePath, db.VolumeSizeGB = "/var/lib/postgresql/data", 10
	web := svc("web")
	web.VolumePath, web.VolumeSizeGB = "/data", 5
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0", Services: []serviceStatus{db, web}})
	})
	if strings.Contains(out, "/var/lib/postgresql/data") {
		t.Errorf("a resource's mount path is in the table:\n%s", out)
	}
	if !strings.Contains(out, "10GB") {
		t.Errorf("a resource's volume lost its size:\n%s", out)
	}
	if !strings.Contains(out, "5GB /data") {
		t.Errorf("a service's mount path went missing:\n%s", out)
	}
}

// What the engine sends now: a resource's size and no path. The column must
// still exist and still say the size.
func TestAResourceVolumeWithNoPathStillShowsItsSize(t *testing.T) {
	db := svc("pg")
	db.Kind = "resource:postgres"
	db.VolumeSizeGB = 10
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0", Services: []serviceStatus{db}})
	})
	if !strings.Contains(out, "VOLUME") || !strings.Contains(out, "10GB") {
		t.Errorf("a resource sent with only its size lost its volume:\n%s", out)
	}
}

// --- scheduled jobs -----------------------------------------------------------

func scheduledRow(expr string, run *runState, next *time.Time) serviceStatus {
	s := jobRow("report", "", 0)
	s.Schedule, s.TimeZone = expr, "UTC"
	s.Actual.Run = run
	s.Actual.Schedule = &scheduleState{NextAt: next}
	return s
}

// Before its first firing a scheduled job is waiting, not failing: nothing has
// run, which is what it is supposed to look like.
func TestAScheduledJobWithNoRunIsWaitingNotFailing(t *testing.T) {
	next := time.Date(2026, 10, 9, 3, 0, 0, 0, time.UTC)
	row := scheduledRow("0 3 * * *", nil, &next)
	if got := state(row); got != "scheduled" {
		t.Fatalf("state %q, want scheduled", got)
	}
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0", Services: []serviceStatus{row}})
	})
	for _, want := range []string{
		"◷  report", "⏱ 0 3 * * *", "◷  └ no run yet · next 2026-10-09 03:00 UTC", "◷ scheduled",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "○") {
		t.Errorf("a waiting schedule was marked failing:\n%s", out)
	}
}

// The same job with nothing in the cluster is still a fault, and one that is
// not scheduled and has no run still reads as failing.
func TestNoRunIsStillFailingUnlessScheduledAndPresent(t *testing.T) {
	missing := scheduledRow("0 3 * * *", nil, nil)
	missing.Actual.Exists = false
	if got := state(missing); got != "failing" {
		t.Errorf("scheduled but absent: %q, want failing", got)
	}
	plain := jobRow("j", "", 0)
	plain.Actual.Run = nil
	if got := state(plain); got != "failing" {
		t.Errorf("one-shot with no run: %q, want failing", got)
	}
	drift := scheduledRow("0 3 * * *", nil, nil)
	drift.InSync = false
	if got := state(drift); got != "starting" {
		t.Errorf("scheduled and drifting: %q, want starting", got)
	}
}

func TestASuspendedScheduleSaysSo(t *testing.T) {
	row := scheduledRow("@daily", nil, nil)
	row.Actual.Schedule.Suspended = true
	if got := state(row); got != "stopped" {
		t.Errorf("state %q, want stopped", got)
	}
	if got, want := runLine(row), "◌  └ no run yet · schedule suspended"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	started := time.Now().Add(-2 * time.Hour)
	finished := started.Add(41 * time.Second)
	done := scheduledRow("@daily", &runState{Revision: 3, Phase: "done", StartedAt: &started, FinishedAt: &finished}, nil)
	done.Actual.Schedule.Suspended = true
	if got := runLine(done); !strings.HasSuffix(got, " · schedule suspended") {
		t.Errorf("got %q", got)
	}
}

func TestAScheduledRunLineAppendsTheNextFiring(t *testing.T) {
	started := time.Now().Add(-3 * time.Hour)
	finished := started.Add(41 * time.Second)
	next := time.Now().Add(21*time.Hour + 30*time.Minute)
	row := scheduledRow("0 3 * * *", &runState{Revision: 3, Phase: "done", StartedAt: &started, FinishedAt: &finished}, &next)
	got := runLine(row)
	// Named by when it started, not by revision: every firing of a template
	// shares revision 3, and "run 3" on each of them says nothing.
	want := "✓  └ run at " + started.UTC().Format("15:04") + " finished 2h ago, took 41s, exit 0"
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, " · next in 21h") {
		t.Errorf("got %q, want prefix %q", got, want)
	}
	row.TimeZone = "Asia/Tokyo"
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	if got := runLine(row); !strings.Contains(got, "run at "+started.In(tokyo).Format("15:04")+" finished") {
		t.Errorf("a firing is named on the schedule's own clock: got %q", got)
	}
	row.TimeZone = ""
	if cell := runPhase(row); cell != "done ⏱ 0 3 * * *" {
		t.Errorf("READY cell %q", cell)
	}
	// A failed scheduled run is failing, schedule or not.
	row.Actual.Run.Phase = "failed"
	if got := state(row); got != "failing" {
		t.Errorf("failed scheduled run: %q", got)
	}
	// A one-shot job has no next firing to append.
	if got := runLine(jobRow("m", "done", 1)); strings.Contains(got, "next") {
		t.Errorf("one-shot run line mentions a next run: %q", got)
	}
}

func TestNoScheduledLegendWithoutAScheduledJob(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0",
			Services: []serviceStatus{jobRow("migrate", "done", 3)}})
	})
	if strings.Contains(out, "◷") {
		t.Errorf("legend mentions a state nothing is in:\n%s", out)
	}
}

// A firing its ttl removed is reported from the platform's record: how it went
// is unchanged by the cleanup, and the line says it is no longer in the cluster.
func TestAnExpiredFiringReadsAsHowItEnded(t *testing.T) {
	started := time.Now().Add(-3 * time.Hour)
	finished := started.Add(41 * time.Second)
	row := scheduledRow("0 3 * * *", &runState{Revision: 3, Phase: "done", StartedAt: &started, FinishedAt: &finished, Expired: true}, nil)
	if got := state(row); got != "done" {
		t.Errorf("state %q, want done", got)
	}
	if got := runLine(row); !strings.HasSuffix(got, "exit 0 (removed after its ttl)") {
		t.Errorf("got %q", got)
	}
	row.Actual.Run.Phase = "failed"
	if got := state(row); got != "failing" {
		t.Errorf("an expired failure still reads as failing: %q", got)
	}
}

// The place rides on the header line, so the one-line shape survives, and a
// server that predates the field leaves the header exactly as it was.
func TestStatusHeaderShowsThePlace(t *testing.T) {
	out := capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0", Cluster: "fr-par-1"})
	})
	if !strings.Contains(out, "project shop  (id 9v3juxz0)  fr-par-1\n") {
		t.Errorf("header does not show the place:\n%s", out)
	}
	out = capture(t, func() {
		printStatusTable(statusResp{Project: "shop", ProjectID: "9v3juxz0"})
	})
	if !strings.Contains(out, "project shop  (id 9v3juxz0)\n") {
		t.Errorf("an empty place changed the header:\n%s", out)
	}
}

func TestProjectsListsThePlace(t *testing.T) {
	fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"projects":[{"id":"9v3juxz0","name":"shop","role":"owner","cluster":"fr-par-1"}]}`))
	})
	out := capture(t, func() {
		if err := cmdProjects(); err != nil {
			t.Fatal(err)
		}
	})
	want := fmt.Sprintf("%-30s  %-10s  %-10s  %s\n", "shop", "9v3juxz0", "fr-par-1", "owner (pays for it)")
	if !strings.Contains(out, want) {
		t.Errorf("projects row = %q, want %q", out, want)
	}
}

func TestInitPrintsThePlaceWhenKnown(t *testing.T) {
	for cluster, want := range map[string]string{
		"fr-par-1": "project shop created (id 9v3juxz0), runs in fr-par-1\n",
		"":         "project shop created (id 9v3juxz0)\n",
	} {
		fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"id":"9v3juxz0","name":"shop","role":"owner","cluster":"` + cluster + `"}`))
		})
		out := capture(t, func() {
			if err := cmdInit("shop"); err != nil {
				t.Fatal(err)
			}
		})
		if out != want {
			t.Errorf("cluster %q: got %q, want %q", cluster, out, want)
		}
	}
}
