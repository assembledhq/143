package deploy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	serverRepo  = "ghcr.io/assembledhq/143-server"
	sandboxRepo = "ghcr.io/assembledhq/143-sandbox"
)

// collectorNow is the fixed clock the collector fixtures use for ages.
var collectorNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func buildSHA(c byte) string { return strings.Repeat(string(c), 40) }

func containerID(n int) string { return fmt.Sprintf("%064d", n) }

func imageID(n int) string { return "sha256:" + fmt.Sprintf("%064x", n) }

func stoppedAgo(d time.Duration) string {
	return collectorNow.Add(-d).Format("2006-01-02T15:04:05.000000000Z")
}

type fakeHostContainer struct {
	id, imageRef, imageID, status, finished string
	worker                                  bool
	created                                 int
	env                                     []string
}

type fakeImage struct {
	id            string
	tags, digests []string
	size          int64
}

// collectorFixture is a synthetic Docker host: containers and images are JSON
// files that a stateful docker() shell function reads and removes.
type collectorFixture struct {
	dir string
}

func newCollectorFixture(t *testing.T, containers []fakeHostContainer, images []fakeImage) collectorFixture {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"containers", "images", "docker-root", "root"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, sub), 0o755), "fixture should create %s", sub)
	}
	for _, c := range containers {
		labels := map[string]string{}
		if c.worker {
			labels["com.docker.compose.service"] = "worker"
		} else {
			labels["com.143.role"] = "session-executor"
		}
		finished := c.finished
		if finished == "" {
			finished = "0001-01-01T00:00:00Z"
		}
		doc := map[string]any{
			"Id":      c.id,
			"Created": fmt.Sprintf("2026-01-01T00:00:%02dZ", c.created),
			"Image":   c.imageID,
			"State":   map[string]any{"Status": c.status, "Running": c.status == "running", "FinishedAt": finished},
			"Config":  map[string]any{"Image": c.imageRef, "Labels": labels, "Env": append([]string{"DATABASE_URL=postgres://synthetic-secret"}, c.env...)},
		}
		data, err := json.Marshal(doc)
		require.NoError(t, err, "fixture container should encode")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "containers", c.id+".json"), data, 0o600), "fixture should store container")
	}
	for _, img := range images {
		doc := map[string]any{"Id": img.id, "RepoTags": img.tags, "RepoDigests": img.digests, "Size": img.size}
		data, err := json.Marshal(doc)
		require.NoError(t, err, "fixture image should encode")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "images", strings.TrimPrefix(img.id, "sha256:")+".json"), data, 0o600), "fixture should store image")
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "free_kib"), []byte("1\n"), 0o600), "fixture should start short of disk")
	return collectorFixture{dir: dir}
}

func (f collectorFixture) setRetained(t *testing.T, output string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "retained"), []byte(output), 0o600), "fixture should store retention output")
}

func (f collectorFixture) addReceipt(t *testing.T, attempt, sha string) {
	t.Helper()
	receipt := filepath.Join(f.dir, "root", ".worker-rollout-receipts", attempt)
	require.NoError(t, os.MkdirAll(receipt, 0o700), "fixture should create receipt")
	require.NoError(t, os.WriteFile(filepath.Join(receipt, "build-sha"), []byte(sha+"\n"), 0o600), "fixture should record receipt build")
}

func (f collectorFixture) root() string { return filepath.Join(f.dir, "root") }

// shell defines docker, df, date and timeout over the fixture. Each
// successful removal frees bumpKiB so admission can observe reclaimed space.
func (f collectorFixture) shell(bumpKiB int) string {
	return fmt.Sprintf(`
fixture=%s
bump_kib=%d
timeout(){ shift 2; "$@"; }
date(){ echo %d; }
flock(){ :; }
sync(){ :; }
bump(){ printf '%%s\n' "$(( $(cat "$fixture/free_kib") + bump_kib ))" >"$fixture/free_kib"; }
df(){
  if [ "$1" = -Pk ]; then printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/test 900000000 1 %%s 1%%%% /data\n' "$(cat "$fixture/free_kib")";
  else printf 'Filesystem Inodes IUsed IFree IUse%%%% Mounted on\n/dev/test 50000000 1 20000000 1%%%% /data\n'; fi
}
docker(){ fixture_docker "$@"; }
fixture_docker(){
  printf 'docker %%s\n' "$*" >>"$fixture/trace"
  local arg status="" all=0 f id
  case "$1" in
    info) [ ! -e "$fixture/fail-info" ] || return 1; echo "$fixture/docker-root" ;;
    builder) ;;
    ps)
      [ ! -e "$fixture/fail-ps" ] || return 1
      for arg; do case "$arg" in -aq) all=1 ;; status=*) status="${arg#status=}" ;; esac; done
      for f in "$fixture"/containers/*.json; do
        [ -e "$f" ] || continue
        jq -r --arg status "$status" --argjson all "$all" '
          select(.Config.Labels["com.docker.compose.service"] == "worker")
          | select(if $status != "" then .State.Status == $status else ($all == 1 or .State.Running) end)
          | "\(.Created) \(.Id)"' "$f"
      done | sort -r | cut -d' ' -f2
      ;;
    container)
      case "$2" in
        inspect) shift 2; for id; do cat "$fixture/containers/$id.json"; done | jq -s . ;;
        prune) ;;
        rm)
          [ "$#" -eq 3 ] || { echo "unexpected container removal flags" >&2; return 1; }
          jq -e '.State.Running == false' "$fixture/containers/$3.json" >/dev/null || return 1
          command rm "$fixture/containers/$3.json"; bump ;;
        *) echo "unexpected docker $*" >&2; return 1 ;;
      esac ;;
    exec)
      [ "$3 $4 $5 $6" = "/docker-entrypoint.sh /bin/worker-deployctl retained-images --json" ] || return 1
      [ -f "$fixture/retained" ] || { echo "usage: worker-deployctl" >&2; return 2; }
      cat "$fixture/retained" ;;
    image)
      case "$2" in
        ls) for f in "$fixture"/images/*.json; do [ -e "$f" ] || continue; jq -r .Id "$f"; done ;;
        inspect)
          shift 2
          for id; do
            case "$id" in
              sha256:*) cat "$fixture/images/${id#sha256:}.json" ;;
              *) cat "$fixture"/images/*.json | jq -se --arg ref "$id" 'map(select((.RepoTags // []) | index($ref))) | length > 0' >/dev/null || return 1 ;;
            esac
          done | jq -s . ;;
        rm)
          [ "$#" -eq 3 ] || { echo "unexpected image removal flags" >&2; return 1; }
          for f in "$fixture"/containers/*.json; do
            [ -e "$f" ] || continue
            if jq -e --arg id "$3" '.Image == $id' "$f" >/dev/null; then echo "conflict: image is being used by a container" >&2; return 1; fi
          done
          command rm "$fixture/images/${3#sha256:}.json"; bump ;;
        *) echo "unexpected docker $*" >&2; return 1 ;;
      esac ;;
    *) echo "unexpected docker $*" >&2; return 1 ;;
  esac
}
`, shellQuote(f.dir), bumpKiB, collectorNow.Unix())
}

func (f collectorFixture) remainingContainers(t *testing.T) []string {
	t.Helper()
	return f.remaining(t, "containers")
}

func (f collectorFixture) remainingImages(t *testing.T) []string {
	t.Helper()
	ids := f.remaining(t, "images")
	for i := range ids {
		ids[i] = "sha256:" + ids[i]
	}
	return ids
}

func (f collectorFixture) remaining(t *testing.T, sub string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.dir, sub))
	require.NoError(t, err, "fixture should list remaining %s", sub)
	names := []string{}
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), ".json"))
	}
	sort.Strings(names)
	return names
}

func (f collectorFixture) trace(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "trace"))
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err, "fixture should read docker trace")
	return string(data)
}

func requireNoForcedOrGenericRemoval(t *testing.T, trace string) {
	t.Helper()
	for _, forbidden := range []string{" -f", "--force", "prune", "rmi"} {
		require.NotContains(t, trace, forbidden, "collection must use only exact, non-force removals")
	}
}

func sortedCopy(values ...string) []string {
	out := append([]string{}, values...)
	sort.Strings(out)
	return out
}

func workerGeneration(n int, status, finished string) fakeHostContainer {
	sha := buildSHA('9')
	return fakeHostContainer{id: containerID(n), worker: true, status: status, finished: finished, created: n,
		imageRef: serverRepo + ":" + sha, imageID: imageID(900)}
}

func TestWorkerCollectorStoppedGenerationRetention(t *testing.T) {
	t.Parallel()
	day := 24 * time.Hour
	tests := []struct {
		name       string
		containers []fakeHostContainer
		settings   string
		failList   bool
		removed    []int
		wantErr    bool
	}{
		{
			name: "keeps newest three and anything within seven days",
			containers: []fakeHostContainer{
				workerGeneration(1, "running", ""),
				workerGeneration(2, "exited", stoppedAgo(1*day)),
				workerGeneration(3, "exited", stoppedAgo(2*day)),
				workerGeneration(4, "exited", stoppedAgo(3*day)),
				workerGeneration(5, "exited", stoppedAgo(4*day)),
				workerGeneration(6, "exited", stoppedAgo(8*day)),
				workerGeneration(7, "exited", stoppedAgo(30*day)),
				workerGeneration(8, "exited", ""),
				{id: containerID(9), status: "exited", finished: stoppedAgo(60 * day), imageRef: serverRepo + ":" + buildSHA('9'), imageID: imageID(900)},
			},
			removed: []int{6, 7},
		},
		{
			name: "old generations within the newest three are kept",
			containers: []fakeHostContainer{
				workerGeneration(1, "exited", stoppedAgo(10*day)),
				workerGeneration(2, "exited", stoppedAgo(20*day)),
				workerGeneration(3, "exited", stoppedAgo(30*day)),
				workerGeneration(4, "exited", stoppedAgo(40*day)),
			},
			removed: []int{4},
		},
		{
			name:       "operator settings are honored",
			containers: []fakeHostContainer{workerGeneration(1, "exited", stoppedAgo(2*day)), workerGeneration(2, "exited", stoppedAgo(3*day))},
			settings:   "WORKER_COLLECTOR_KEEP_GENERATIONS=1\nWORKER_COLLECTOR_GENERATION_MAX_AGE_HOURS=24\n",
			removed:    []int{2},
		},
		{
			name: "deadline keeps the generations it has not reached",
			containers: []fakeHostContainer{
				workerGeneration(1, "exited", stoppedAgo(10*day)),
				workerGeneration(2, "exited", stoppedAgo(20*day)),
				workerGeneration(3, "exited", stoppedAgo(30*day)),
				workerGeneration(4, "exited", stoppedAgo(40*day)),
				workerGeneration(5, "exited", stoppedAgo(50*day)),
			},
			// Each removal advances bash's clock past the collector deadline.
			settings: "timeout(){ shift 2; if [ \"$1 $2 $3\" = \"docker container rm\" ]; then SECONDS=$((SECONDS + 1000)); fi; \"$@\"; }\n",
			removed:  []int{4},
		},
		{
			name:       "invalid settings keep everything",
			containers: []fakeHostContainer{workerGeneration(1, "exited", stoppedAgo(30*day)), workerGeneration(2, "exited", stoppedAgo(40*day)), workerGeneration(3, "exited", stoppedAgo(50*day)), workerGeneration(4, "exited", stoppedAgo(60*day))},
			settings:   "WORKER_COLLECTOR_KEEP_GENERATIONS=0\n",
			wantErr:    true,
		},
		{
			name:       "listing failure keeps everything",
			containers: []fakeHostContainer{workerGeneration(1, "exited", stoppedAgo(30*day)), workerGeneration(2, "exited", stoppedAgo(40*day)), workerGeneration(3, "exited", stoppedAgo(50*day)), workerGeneration(4, "exited", stoppedAgo(60*day))},
			failList:   true,
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture := newCollectorFixture(t, tt.containers, nil)
			if tt.failList {
				require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "fail-ps"), nil, 0o600), "fixture should fail container listing")
			}
			output, err := runWorkerShell(t, "", fixture.shell(0)+tt.settings+"worker_collect_stopped_generations")
			if tt.wantErr {
				require.Error(t, err, "uncertain retention must be reported: %s", output)
			} else {
				require.NoError(t, err, "generation collection should succeed: %s", output)
			}
			expected := []string{}
			removed := map[string]bool{}
			for _, n := range tt.removed {
				removed[containerID(n)] = true
			}
			for _, c := range tt.containers {
				if !removed[c.id] {
					expected = append(expected, c.id)
				}
			}
			require.Equal(t, sortedCopy(expected...), fixture.remainingContainers(t), "only old generations beyond the newest kept set may be removed")
			trace := fixture.trace(t)
			requireNoForcedOrGenericRemoval(t, trace)
			for _, n := range tt.removed {
				require.Contains(t, trace, "docker container rm "+containerID(n)+"\n", "removal should name the exact stopped generation")
			}
		})
	}
}

// imageProtectionFixture covers every protection source next to images that
// nothing protects.
func imageProtectionFixture(t *testing.T) (collectorFixture, map[string]string, []string) {
	t.Helper()
	current, running, stopped, receipt, guard, retained, old, used, extra := buildSHA('c'), buildSHA('a'), buildSHA('b'), buildSHA('d'), buildSHA('e'), buildSHA('f'), buildSHA('1'), buildSHA('2'), buildSHA('3')
	ids := map[string]string{}
	images := []fakeImage{}
	add := func(name string, n int, tags []string, digests []string) {
		ids[name] = imageID(n)
		images = append(images, fakeImage{id: imageID(n), tags: tags, digests: digests, size: 1 << 20})
	}
	add("current server", 1, []string{serverRepo + ":" + current}, []string{serverRepo + "@sha256:" + strings.Repeat("1", 64)})
	add("current sandbox", 2, []string{sandboxRepo + ":" + current}, nil)
	add("running server", 3, []string{serverRepo + ":" + running}, nil)
	add("running sandbox", 4, []string{sandboxRepo + ":" + running}, nil)
	add("stopped generation server", 5, []string{serverRepo + ":" + stopped}, nil)
	add("stopped generation sandbox", 6, []string{sandboxRepo + ":" + stopped}, nil)
	add("receipt server", 7, []string{serverRepo + ":" + receipt}, nil)
	add("receipt sandbox", 8, []string{sandboxRepo + ":" + receipt}, nil)
	add("rollback guard server", 9, []string{serverRepo + ":" + guard}, nil)
	add("retained server", 10, []string{serverRepo + ":" + retained}, nil)
	add("retained sandbox", 11, []string{sandboxRepo + ":" + retained}, nil)
	add("retained digest-only", 12, nil, []string{serverRepo + "@sha256:" + strings.Repeat("4", 64)})
	add("old server", 13, []string{serverRepo + ":" + old}, []string{serverRepo + "@sha256:" + strings.Repeat("5", 64)})
	add("old sandbox", 14, []string{sandboxRepo + ":" + old}, nil)
	add("unreferenced digest-only", 15, nil, []string{serverRepo + "@sha256:" + strings.Repeat("6", 64)})
	add("latest tag", 16, []string{serverRepo + ":latest"}, nil)
	add("tagged in another repository", 17, []string{serverRepo + ":" + extra, "example.invalid/other:" + extra}, nil)
	add("sandbox dns", 18, []string{"143-sandbox-dns:local"}, nil)
	add("health check", 19, []string{"busybox:1.36.1"}, nil)
	add("used by a stopped executor", 20, []string{serverRepo + ":" + used}, nil)
	add("dangling", 21, nil, nil)
	containers := []fakeHostContainer{
		{id: containerID(1), worker: true, status: "running", created: 9, imageRef: serverRepo + ":" + running, imageID: ids["running server"],
			env: []string{"SANDBOX_IMAGE=" + sandboxRepo + ":" + running, "SESSION_EXECUTOR_IMAGE=" + serverRepo + ":" + running}},
		{id: containerID(2), worker: true, status: "exited", created: 5, finished: stoppedAgo(time.Hour), imageRef: serverRepo + ":" + stopped, imageID: ids["stopped generation server"],
			env: []string{"SANDBOX_IMAGE=" + sandboxRepo + ":" + stopped}},
		{id: containerID(3), status: "exited", finished: stoppedAgo(time.Hour), imageRef: serverRepo + ":" + used, imageID: ids["used by a stopped executor"]},
	}
	fixture := newCollectorFixture(t, containers, images)
	fixture.setRetained(t, `{
  "protected_images": [
    "`+serverRepo+`:`+retained+`",
    "`+serverRepo+`@sha256:`+strings.Repeat("4", 64)+`"
  ]
}
`)
	fixture.addReceipt(t, "worker-20260101T000000Z-older", buildSHA('7'))
	fixture.addReceipt(t, "worker-20260301T000000Z-a", receipt)
	fixture.addReceipt(t, "worker-20260401T000000Z-b", running)
	fixture.addReceipt(t, "worker-20260501T000000Z-c", running)
	fixture.addReceipt(t, "worker-20260502T000000Z-d", stopped)
	env := "IMAGE_TAG=" + current + "\nBINARY_ROLLBACK_GUARD_TAG=" + guard + "\n"
	return fixture, ids, []string{env}
}

func TestWorkerCollectorImageProtections(t *testing.T) {
	t.Parallel()
	fixture, ids, env := imageProtectionFixture(t)
	output, err := runWorkerShell(t, "", fixture.shell(0)+env[0]+"worker_collect_images "+shellQuote(fixture.root()))
	require.NoError(t, err, "image collection should succeed: %s", output)
	removed := []string{"old server", "old sandbox", "unreferenced digest-only"}
	expected := []string{}
	for name, id := range ids {
		keep := true
		for _, r := range removed {
			if r == name {
				keep = false
			}
		}
		if keep {
			expected = append(expected, id)
		}
	}
	require.Equal(t, sortedCopy(expected...), fixture.remainingImages(t), "only images that no protection source covers may be removed")
	trace := fixture.trace(t)
	requireNoForcedOrGenericRemoval(t, trace)
	for _, name := range removed {
		require.Contains(t, trace, "docker image rm "+ids[name]+"\n", "removal should use the exact image ID for %s", name)
	}
	require.Contains(t, trace, "docker image rm "+ids["used by a stopped executor"]+"\n", "Docker's own in-use refusal is the backstop for container references")
	require.Contains(t, output, "Worker images: removed 3", "the reclaimed image count should be logged")
	require.Contains(t, output, "Docker kept 1 still in use", "in-use refusals should be reported as kept, not failures")
	require.NotContains(t, output, "synthetic-secret", "worker environment values must never be logged")
}

func TestWorkerCollectorImagesFailClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, setup string
	}{
		{name: "running worker predates retained-images", setup: `command rm "$fixture/retained"`},
		{name: "unexpected retention output", setup: `printf '{"retained_images":2}\n' >"$fixture/retained"`},
		{name: "extra output around retention", setup: `printf 'banner\n{"protected_images":[]}\n' >"$fixture/retained"`},
		{name: "no running worker", setup: `command rm "$fixture/containers/` + containerID(1) + `.json"`},
		{name: "worker generations cannot be listed", setup: `touch "$fixture/fail-ps"`},
		{name: "invalid rollback build setting", setup: `WORKER_COLLECTOR_KEEP_RECEIPT_BUILDS=none`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture, _, env := imageProtectionFixture(t)
			before := fixture.remainingImages(t)
			output, err := runWorkerShell(t, "", fixture.shell(0)+env[0]+tt.setup+"\nworker_collect_images "+shellQuote(fixture.root()))
			require.Error(t, err, "unknown protection must be reported: %s", output)
			require.Contains(t, output, "no images were removed", "the reason for keeping every image should be logged")
			require.Equal(t, before, fixture.remainingImages(t), "no image may be removed when any protection source is unknown")
			require.NotContains(t, fixture.trace(t), "docker image rm", "no removal may be attempted without complete protection")
		})
	}
}

func TestWorkerHostCollectRemovesGenerationsWhenRetentionIsUnknown(t *testing.T) {
	t.Parallel()
	fixture := newCollectorFixture(t, []fakeHostContainer{
		workerGeneration(1, "running", ""),
		workerGeneration(2, "exited", stoppedAgo(1*time.Hour)),
		workerGeneration(3, "exited", stoppedAgo(2*time.Hour)),
		workerGeneration(4, "exited", stoppedAgo(3*time.Hour)),
		workerGeneration(5, "exited", stoppedAgo(30*24*time.Hour)),
	}, []fakeImage{{id: imageID(1), tags: []string{serverRepo + ":" + buildSHA('1')}}})
	output, err := runWorkerShell(t, "", fixture.shell(0)+"IMAGE_TAG="+buildSHA('c')+"\nworker_host_collect "+shellQuote(fixture.root()))
	require.Error(t, err, "incomplete collection should be reported to the caller")
	require.Equal(t, sortedCopy(containerID(1), containerID(2), containerID(3), containerID(4)), fixture.remainingContainers(t), "generation retention does not depend on database retention")
	require.Equal(t, []string{imageID(1)}, fixture.remainingImages(t), "images stay when retention cannot be read: %s", output)
}

func TestWorkerAdmissionReclaimsOnlyWhenShortAndLocked(t *testing.T) {
	t.Parallel()
	const required = (10240 + 8192) * 1024
	tests := []struct {
		name                     string
		reclaim, lockFile, other bool
		startKiB, bumpKiB        int
		wantPass, wantCollection bool
		wantOutput               string
	}{
		{name: "short host passes after collection", reclaim: true, lockFile: true, startKiB: 1, bumpKiB: required, wantPass: true, wantCollection: true, wantOutput: "passed after collection"},
		{name: "still short after collection", reclaim: true, lockFile: true, startKiB: 1, bumpKiB: 1, wantCollection: true, wantOutput: "still short after collection"},
		{name: "sufficient capacity never collects", reclaim: true, lockFile: true, startKiB: required, wantPass: true},
		{name: "operator probe stays read-only", lockFile: true, startKiB: 1, bumpKiB: required, wantOutput: "insufficient_disk"},
		{name: "no rollout lock to hold", reclaim: true, startKiB: 1, bumpKiB: required, wantOutput: "insufficient_disk"},
		{name: "non-capacity refusal is not collectible", reclaim: true, lockFile: true, other: true, startKiB: 1, bumpKiB: required, wantOutput: "docker_root_probe_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture, _, env := imageProtectionFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "free_kib"), fmt.Appendf(nil, "%d\n", tt.startKiB), 0o600), "fixture should set initial capacity")
			if tt.lockFile {
				require.NoError(t, os.WriteFile(filepath.Join(fixture.root(), ".worker-rollout.lock"), nil, 0o600), "fixture should expose the rollout lock")
			}
			source, err := os.ReadFile("scripts/deploy-worker-admission.sh")
			require.NoError(t, err, "should load actual admission helper")
			start := strings.Index(string(source), "worker_host_admission() {")
			end := strings.Index(string(source), "\nif [ \"${BASH_SOURCE[0]}\"")
			require.Greater(t, end, start, "fixture should isolate the host function from the SSH entry point")
			body := fixture.shell(tt.bumpKiB) + env[0]
			if tt.other {
				require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "fail-info"), nil, 0o600), "fixture should fail the Docker root probe")
			}
			reclaim := "0"
			if tt.reclaim {
				reclaim = "1"
			}
			before := fixture.remainingImages(t)
			output, err := runWorkerShell(t, string(source)[start:end], body+"worker_host_admission "+shellQuote(fixture.root())+" "+shellQuote(fixture.root())+" "+shellQuote(filepath.Join(fixture.root(), "legacy.lock"))+" "+reclaim)
			if tt.wantPass {
				require.NoError(t, err, "admission should pass: %s", output)
			} else {
				require.Error(t, err, "admission should refuse: %s", output)
			}
			if tt.wantOutput != "" {
				require.Contains(t, output, tt.wantOutput, "private admission log should explain the outcome")
			}
			trace := fixture.trace(t)
			requireNoForcedOrGenericRemoval(t, trace)
			if tt.wantCollection {
				require.Contains(t, trace, "docker image rm", "a short, locked host should collect once")
				require.NotEqual(t, before, fixture.remainingImages(t), "collection should reclaim unprotected images")
				require.Equal(t, 1, strings.Count(trace, "docker image ls"), "collection should run exactly once")
			} else {
				for line := range strings.SplitSeq(strings.TrimSpace(trace), "\n") {
					require.True(t, strings.HasPrefix(line, "docker info "), "only capacity probes may run without a collectible shortage: %s", trace)
				}
				require.Equal(t, before, fixture.remainingImages(t), "no image may be removed")
			}
		})
	}
}

func TestWorkerAttemptGateReclaimsButGuardianDoesNot(t *testing.T) {
	t.Parallel()
	const required = (10240 + 8192) * 1024
	t.Run("pre-start gate inside an attempt collects once", func(t *testing.T) {
		t.Parallel()
		fixture, _, env := imageProtectionFixture(t)
		directory := filepath.Join(fixture.root(), ".worker-rollout")
		require.NoError(t, os.MkdirAll(directory, 0o700), "fixture should hold an attempt latch")
		require.NoError(t, os.WriteFile(filepath.Join(directory, "attempt"), []byte("attempt-a\n"), 0o600), "fixture should bind the attempt")
		require.NoError(t, os.WriteFile(filepath.Join(directory, "build-sha"), []byte(buildSHA('c')+"\n"), 0o600), "fixture should bind the build")
		function := extractTopLevelShellFunction(t, workerRolloutScript(t), "worker_host_disk_capacity_preflight", "finish_worker_rollout_guard")
		output, err := runWorkerShell(t, function, fixture.shell(required)+env[0]+`WORKER_ROLLOUT_ATTEMPT=attempt-a
worker_host_disk_capacity_preflight pre-start `+shellQuote(directory)+`
[ ! -e `+shellQuote(filepath.Join(directory, "failure.json"))+` ] && echo reclaimed-without-failure
printf '1\n' >"$fixture/free_kib"
if worker_host_disk_capacity_preflight pre-start `+shellQuote(directory)+`; then echo unexpected-second-pass; fi
`)
		require.NoError(t, err, "collection should let the attempt proceed: %s", output)
		require.Contains(t, output, "reclaimed-without-failure", "a reclaimed host must not record a capacity failure")
		require.NotContains(t, output, "unexpected-second-pass", "a second shortage in the same attempt must be refused")
		require.Equal(t, 1, strings.Count(fixture.trace(t), "docker image ls"), "one process collects at most once")
		_, statErr := os.Stat(filepath.Join(directory, "failure.json"))
		require.NoError(t, statErr, "the second refusal keeps its durable capacity receipt")
	})
	t.Run("guardian pre-pull refusal stays fast and retryable", func(t *testing.T) {
		t.Parallel()
		fixture, _, _ := imageProtectionFixture(t)
		function := extractTopLevelShellFunction(t, workerRolloutScript(t), "worker_rollout_guard", "finish_worker_rollout_guard")
		output, err := runWorkerShell(t, function, fixture.shell(required)+"worker_rollout_guard attempt-a "+buildSHA('c')+" "+shellQuote(fixture.root())+" "+shellQuote(fixture.root())+" "+shellQuote(filepath.Join(fixture.root(), "legacy.lock"))+" </dev/null")
		require.Error(t, err, "a short host should still be refused by the guardian")
		require.NotContains(t, output, "ready:", "the refusal must not authorize the attempt")
		require.NotContains(t, fixture.trace(t), "docker ps", "the guardian must not collect inside its 30s readiness window")
		_, statErr := os.Stat(filepath.Join(fixture.root(), ".worker-rollout-rejections", "attempt-a", "capacity.json"))
		require.NoError(t, statErr, "the refusal must stay a retryable rejection")
	})
}

func TestRoutineWorkerPruneCollectsWithProtections(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, mode string
		imageTag   bool
		wantImages bool
	}{
		{name: "routine deploy collects generations and images", mode: "routine", imageTag: true, wantImages: true},
		{name: "maintenance keeps its container prune and collects images", mode: "maintenance", imageTag: true, wantImages: true},
		{name: "no target build keeps images", mode: "routine"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture, ids, env := imageProtectionFixture(t)
			old := workerGeneration(40, "exited", stoppedAgo(30*24*time.Hour))
			data, err := json.Marshal(map[string]any{
				"Id": old.id, "Created": "2026-01-01T00:00:01Z", "Image": imageID(13),
				"State":  map[string]any{"Status": "exited", "Running": false, "FinishedAt": old.finished},
				"Config": map[string]any{"Image": serverRepo + ":" + buildSHA('1'), "Labels": map[string]string{"com.docker.compose.service": "worker"}},
			})
			require.NoError(t, err, "fixture generation should encode")
			for n := 41; n <= 43; n++ {
				g := workerGeneration(n, "exited", stoppedAgo(time.Duration(n)*time.Hour))
				gen, err := json.Marshal(map[string]any{"Id": g.id, "Created": "2026-01-01T00:00:02Z", "Image": imageID(5), "State": map[string]any{"Status": "exited", "Running": false, "FinishedAt": g.finished}, "Config": map[string]any{"Image": serverRepo + ":" + buildSHA('b'), "Labels": map[string]string{"com.docker.compose.service": "worker"}}})
				require.NoError(t, err, "fixture generation should encode")
				require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "containers", g.id+".json"), gen, 0o600), "fixture should store recent generation")
			}
			require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "containers", old.id+".json"), data, 0o600), "fixture should store old generation pinning the old image")
			function := extractShellFunction(t, workerRolloutScript(t), "prune_unused_docker_resources", "run_worker_session_deploy_guardrail")
			body := fixture.shell(0) + env[0] + "DEPLOY_MODE=" + tt.mode + "\n"
			if !tt.imageTag {
				body += "IMAGE_TAG=\n"
			}
			body += `run_worker_deployctl(){ :; }
worker_host_disk_capacity_preflight(){ echo unexpected-late-capacity-probe; return 1; }
prune_unused_docker_resources worker
[ "$WORKER_HOST_COLLECTION_DONE" = 1 ] && echo collection-recorded
`
			output, err := runWorkerShell(t, function, body)
			require.NoError(t, err, "prune should succeed: %s", output)
			trace := fixture.trace(t)
			require.NotContains(t, trace, "image prune", "worker images are only removed by the protection-aware collector")
			require.NotContains(t, trace, "docker image rm "+ids["current server"], "the target build is never removed")
			require.Contains(t, output, "collection-recorded", "later disk gates in this deploy must not collect again")
			require.NotContains(t, output, "unexpected-late-capacity-probe", "the protected target sandbox image must survive collection")
			if tt.mode == "routine" {
				require.NotContains(t, trace, "container prune", "routine deploys remove only old generations by exact ID")
				require.NotContains(t, fixture.remainingContainers(t), old.id, "old generation beyond retention should be removed")
			} else {
				require.Contains(t, trace, "container prune", "maintenance keeps its explicit container prune")
			}
			if tt.wantImages {
				images := fixture.remainingImages(t)
				require.NotContains(t, images, imageID(15), "an unreferenced digest-only worker image should be collected")
				if tt.mode == "routine" {
					require.NotContains(t, images, imageID(13), "the image pinned only by the removed generation should be collected")
					require.NotContains(t, images, imageID(14), "its sandbox sibling is unprotected once that generation is gone")
				} else {
					require.Contains(t, images, imageID(13), "a stopped generation the collector kept still protects its server image")
					require.Contains(t, images, imageID(14), "a kept stopped generation protects its build's sandbox image too")
				}
			} else {
				require.NotContains(t, trace, "docker image ls", "without a target build no image is collected")
			}
		})
	}
}

func TestWorkerAdmissionEntryPointForwardsReclaimAndTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, reclaim, tag string
		wantCall, wantEnv  string
	}{
		{name: "fleet admission collects and protects the target", reclaim: "1", tag: buildSHA('c'), wantCall: "worker_host_admission \"\" \"\" \"\" 1", wantEnv: "IMAGE_TAG=" + buildSHA('c')},
		{name: "operator probe stays read-only", reclaim: "", wantCall: "worker_host_admission \"\" \"\" \"\" 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755), "fixture should create bin")
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/usr/bin/env bash
printf '%s\n' "${@: -1}" >"$CAPTURE.cmd"
cat >"$CAPTURE.payload"
`), 0o755), "fixture should capture the remote payload")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			args := []string{"scripts/deploy-worker-admission.sh", "worker-host", "synthetic-key"}
			if tt.tag != "" {
				args = append(args, tt.tag)
			}
			cmd := exec.CommandContext(ctx, "bash", args...)
			capture := filepath.Join(dir, "capture")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CAPTURE="+capture, "WORKER_ADMISSION_RECLAIM="+tt.reclaim)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "entry point should hand off to ssh: %s", output)
			payload, err := os.ReadFile(capture + ".payload")
			require.NoError(t, err, "payload should be captured")
			remote, err := os.ReadFile(capture + ".cmd")
			require.NoError(t, err, "remote command should be captured")
			require.Contains(t, string(payload), "worker_disk_capacity_reclaim ()", "remote shell needs the collector to self-heal")
			require.Contains(t, string(payload), "worker_collect_images ()", "remote shell needs the image collector")
			require.True(t, strings.HasSuffix(strings.TrimSpace(string(payload)), tt.wantCall), "remote call should carry the reclaim mode: %s", payload)
			if tt.wantEnv != "" {
				require.Contains(t, string(remote), tt.wantEnv, "the target build should be protected on the host")
			} else {
				require.NotContains(t, string(remote), "IMAGE_TAG=", "no target build is forwarded when none is given")
			}
			_, err = exec.CommandContext(ctx, "bash", "-n", capture+".payload").CombinedOutput()
			require.NoError(t, err, "remote payload should be valid bash")
		})
	}
}

func TestFleetAdmissionRequestsReclaimWithTargetBuild(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scripts := filepath.Join(root, "deploy", "scripts")
	require.NoError(t, os.MkdirAll(scripts, 0o755), "fixture should isolate fleet execution")
	fleet, err := os.ReadFile("scripts/deploy-fleet.sh")
	require.NoError(t, err, "fixture should read actual fleet control flow")
	require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy-fleet.sh"), fleet, 0o755), "fixture should run actual fleet script")
	writeFleetAdmissionFixtures(t, scripts)
	require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy-worker-admission.sh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
printf 'check:%s:%s:%s\n' "$1" "${3:-}" "${WORKER_ADMISSION_RECLAIM:-}" >>"$TRACE"
`), 0o755), "fixture should record the admission request")
	require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755), "fixture should avoid host access")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	trace := filepath.Join(root, "trace")
	tag := buildSHA('c')
	cmd := exec.CommandContext(ctx, "bash", filepath.Join(scripts, "deploy-fleet.sh"), "synthetic-key", tag)
	cmd.Env = append(os.Environ(), "TRACE="+trace, "FLEET_HOSTS=app:app-host,worker:worker-a", "DEPLOY_MODE=routine", "WORKER_DEPLOY_JOBS=1", "DEPLOY_FLEET_LOG_DIR="+filepath.Join(root, "logs"), "BINARY_ROLLBACK_GUARD_TAG=", "BINARY_ROLLBACK_SCHEMA_VERSION=", "WORKER_ADMISSION_RECLAIM=")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "fleet deploy should pass admission: %s", output)
	data, err := os.ReadFile(trace)
	require.NoError(t, err, "fixture should record admission")
	require.Equal(t, "check:worker-a:"+tag+":1\n", string(data), "fleet admission should collect when short and protect the target build")
}
