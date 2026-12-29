package webui

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zjshen14/agy-hq/internal/approvals"
	"github.com/zjshen14/agy-hq/internal/kernel"
	"github.com/zjshen14/agy-hq/internal/living"
	"github.com/zjshen14/agy-hq/internal/needsme"
	"github.com/zjshen14/agy-hq/internal/obs/metrics"
	"github.com/zjshen14/agy-hq/internal/radar"
	"github.com/zjshen14/agy-hq/internal/store"
)

// SyncMarkdownConsole invalidates the live Console cache, reconciles Front Desk and approval state,
// refreshes cached SessionStart Radar Needs Me counts, removes any legacy static console files
// (CONSOLE.md, hq_console.md, hq_console_live.html — retired per RFC-0039), and mirrors
// custom user Living Spaces into the active Front Desk ArtifactDir.
func SyncMarkdownConsole(vaultDir string) error {
	return syncMarkdownConsoleWithTrigger(vaultDir, "sync")
}

// SyncMarkdownConsoleForHook refreshes live Console/Radar state on hook hot paths
// (SessionStart, PreToolUse, Stop). When `hq daemon` is active, it delegates asynchronously
// (~1ms loopback POST /api/console-sync); otherwise it runs bounded in-process (synchronous in tests).
// Returns true if the bounded in-process sync hit timeout before completing.
func SyncMarkdownConsoleForHook(vaultDir string, timeout time.Duration) bool {
	return SyncMarkdownConsoleForHookWithOptions(vaultDir, timeout, false)
}

// SyncMarkdownConsoleForHookWithOptions behaves like SyncMarkdownConsoleForHook and, when
// wakeEvents is true, forwards `?wake_events=1` to the unsandboxed loopback daemon (RFC-0045 §3.4).
// Returns true if the bounded in-process sync hit timeout before completing.
func SyncMarkdownConsoleForHookWithOptions(vaultDir string, timeout time.Duration, wakeEvents bool) bool {
	if !store.InGoTest() && RequestDaemonConsoleSyncWithOptions(vaultDir, wakeEvents) {
		return false
	}
	if timeout <= 0 || store.InGoTest() {
		_ = syncMarkdownConsoleWithTrigger(vaultDir, "hook_sync")
		return false
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = syncMarkdownConsoleWithTrigger(vaultDir, "hook_sync")
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return false
	case <-timer.C:
		metrics.Observe(vaultDir, "console.sync_timeout", float64(timeout.Milliseconds()), false, metrics.Attr("trigger", "hook_sync"))
		return true
	}
}

func syncMarkdownConsoleWithTrigger(vaultDir, trigger string) error {
	unlock := lockConsoleRender(vaultDir)
	defer unlock()
	defer consoleRenderGen.Add(1)
	span := metrics.Begin(vaultDir, "console.sync", metrics.Attr("trigger", trigger))
	defer span.End(nil)

	invalidateStateCache(vaultDir)
	now := time.Now()
	tRec := now
	kernel.ReconcileFrontDeskFromTranscript(vaultDir, "")
	_, _ = approvals.ReconcileAskRejections(vaultDir, "", "", now)
	_, _ = approvals.ReconcileLocalGitProposals(vaultDir, now)
	span.MarkSince("reconcile_ms", tRec)

	_ = radar.SaveNeedsMeCounts(vaultDir, needsme.LoadCounts(vaultDir, now), now)

	// Clean up retired static console snapshots if present on disk.
	_ = os.Remove(filepath.Join(vaultDir, "CONSOLE.md"))
	_ = os.Remove(filepath.Join(living.SpaceDir(vaultDir, ConsoleLivingSpaceSlug), "index.html"))

	if fd, ok := kernel.GetFrontDesk(vaultDir); ok {
		if artDir := strings.TrimSpace(fd.ArtifactDir); artDir != "" {
			kernel.RemoveConsoleArtifacts(artDir)
			if spaces, err := living.List(vaultDir); err == nil && len(spaces) > 0 {
				syncUserLivingSpaceArtifacts(vaultDir, artDir, spaces)
			}
		}
	}
	return nil
}
