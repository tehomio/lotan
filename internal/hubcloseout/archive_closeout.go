package hubcloseout

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// The archive-only closeout: a drain's finished epic whose epic/<id> branch
// already landed (absent, or nothing ahead of the default branch) while its
// OpenSpec change is still active there would be held by the OpenSpec guard
// forever, because nothing is left to integrate that would archive it. The
// runner instead archives the change on a dedicated branch off the default
// branch, opens one pull request for it and records that pull request as the
// drain's closeout (Head = the archive branch), so the shared closeout gate
// tracks it like an integration pull request and the epic closes once the
// archive has merged.

// archiveBranchPrefix is the head branch of an epic's archive-only closeout:
// openspec-archive/<epic id>.
const archiveBranchPrefix = "openspec-archive/"

// archiveBranch is epic id's archive-only closeout branch.
func archiveBranch(id string) string { return archiveBranchPrefix + id }

// archiveTitle is the Conventional Commit subject of the archive commit and
// the title of its pull request.
func archiveTitle(change, id string) string {
	return fmt.Sprintf("chore(openspec): archive %s (%s)", change, id)
}

// archiveCloseout opens (or adopts) the archive-only closeout pull request of
// the drain's own epic rec, held by nothing but its active OpenSpec change,
// and persists it as the drain's closeout in stage pr-open. It never merges,
// never force-pushes and never pushes the default branch. A failure counts
// against the drain's closeout failures, as a failed close does.
func (d *drainPass) archiveCloseout(rec beads.Record) error {
	id := rec.ID
	children, err := d.bc.Children(id)
	if err != nil {
		d.r.o.Log.Warn("hub epic closeout: cannot re-read children", "epic", id, "err", err)
		return nil
	}
	if len(children) > 0 {
		return nil
	}
	change, ok := closeout.OpenSpecChangeOf(rec)
	if !ok {
		return nil
	}
	if d.fg == nil {
		d.r.o.Log.Warn("hub epic closeout: held, no forge can open the archive PR", "repo", d.repo.HubRepoID, "epic", id, "change", change)
		return nil
	}
	head := archiveBranch(id)
	if err := validRef(head); err != nil || head == defaultBranch(d.repo) {
		return d.archiveFailed(id, fmt.Errorf("cannot name an archive branch for %s", id))
	}
	if pr := d.fg.PullRequestForBranch(head); pr != nil && pr.State == model.PrOpen {
		d.r.o.Log.Info("hub epic closeout: adopting the open archive PR", "repo", d.repo.HubRepoID, "epic", id, "pr", pr.Number)
		return d.archiveOpened(id, head, pr)
	}
	reuse, err := d.archivedOn(rec, change, head)
	if err != nil {
		return d.archiveFailed(id, err)
	}
	if !reuse {
		if err := d.pushArchive(id, change, head); err != nil {
			return d.archiveFailed(id, err)
		}
	}
	pr, err := d.fg.CreatePullRequest(forge.CreatePROptions{
		Head: head, Base: defaultBranch(d.repo), Title: archiveTitle(change, id),
		Body: fmt.Sprintf("Archive-only closeout for epic %s: its integration branch already landed on %s, "+
			"but the OpenSpec change %s is still active there.\n\n"+
			"This pull request syncs the change's delta specs into openspec/specs/ and moves it to "+
			"openspec/changes/archive/. The hub holds %s open until it is merged; it never merges it.",
			id, defaultBranch(d.repo), change, id),
		Labels: d.archiveLabels(),
	})
	var metadataErr *forge.MetadataError
	if errors.As(err, &metadataErr) && pr != nil {
		d.r.o.Log.Warn("hub epic closeout: archive PR metadata", "repo", d.repo.HubRepoID, "epic", id, "err", scrubErr(err))
	} else if err != nil {
		return d.archiveFailed(id, fmt.Errorf("cannot open the archive pull request %s -> %s: %w", head, defaultBranch(d.repo), err))
	}
	d.r.o.Log.Info("hub epic closeout: opened the archive PR", "repo", d.repo.HubRepoID, "epic", id, "change", change, "pr", pr.Number)
	return d.archiveOpened(id, head, pr)
}

// archiveOpened persists pr, the archive closeout of id on head, in stage
// pr-open and resets the failure count.
func (d *drainPass) archiveOpened(id, head string, pr *model.PullRequest) error {
	d.fails = 0
	sink := &drainSink{d: d, epic: id, own: true}
	return sink.Upsert(model.EpicCloseout{
		Epic: id, Stage: model.CloseoutPROpen, PRNumber: int(pr.Number), PRURL: pr.URL, PRCI: string(pr.CI), Head: head,
	})
}

// archivedOn reports whether head already carries the archive of change (a
// previous pass pushed it but could not open the pull request): it exists on
// the remote, is ahead of the default branch and no longer has the change.
func (d *drainPass) archivedOn(rec beads.Record, change, head string) (bool, error) {
	_, exists, err := closeout.RemoteBranchTip(d.runner, d.path, mirrorRemote, head)
	if err != nil {
		return false, fmt.Errorf("cannot ask %s whether %s exists: %w", mirrorRemote, head, err)
	}
	if !exists {
		return false, nil
	}
	ref := mirrorRemote + "/" + head
	r, err := d.runner.Run([]string{"git", "-C", d.path, "rev-list", "--count", d.base() + ".." + ref}, process.Options{NoCheck: true})
	if err != nil || r.ReturnCode != 0 {
		return false, nil // not fetched yet: the push decides
	}
	if n, perr := strconv.Atoi(strings.TrimSpace(r.Stdout)); perr != nil || n == 0 {
		return false, nil
	}
	return closeout.ReadOpenSpecChange(d.runner, d.path, rec, change, ref, d.logGuardError) == closeout.VerdictArchived, nil
}

// pushArchive archives change in a hookless worktree of the default branch,
// commits it as `chore(openspec): archive <change> (<id>)` and pushes it to
// head without forcing, so an unrelated head already on the remote rejects
// the push.
func (d *drainPass) pushArchive(id, change, head string) error {
	return d.r.o.Mirrors.worktree(d.repo, d.path, d.runner, d.base(), func(wt *Worktree) error {
		err := wt.Archive(d.ctx, change, id)
		var refusal *supervisorflows.ArchiveRefusal
		if errors.As(err, &refusal) {
			return fmt.Errorf("archiving OpenSpec change %s was refused (%s): %s", change,
				supervisorflows.Scrub(refusal.Reason, 64), supervisorflows.Scrub(refusal.Detail, maxCloseoutErrBytes))
		}
		if err != nil {
			return fmt.Errorf("archiving OpenSpec change %s failed: %w", change, err)
		}
		msg := archiveTitle(change, id) + "\n\nEpic: " + id
		if _, err := wt.git("commit", "--amend", "--no-verify", "-m", msg); err != nil {
			return fmt.Errorf("cannot word the archive commit: %w", err)
		}
		if err := wt.Push(d.ctx, head); err != nil {
			return fmt.Errorf("cannot push %s: %w", head, err)
		}
		return nil
	})
}

// archiveLabels is the labels the archive pull request carries.
func (d *drainPass) archiveLabels() []string {
	if d.r.o.ArchiveLabels == nil {
		return nil
	}
	return d.r.o.ArchiveLabels(d.ctx, d.repo)
}

// archiveFailed reports a failed archive-only closeout and counts it against
// the drain like a failed close (parking the epic on the last one).
func (d *drainPass) archiveFailed(id string, err error) error {
	d.r.o.Log.Warn("hub epic closeout: archive-only closeout failed", "repo", d.repo.HubRepoID, "epic", id, "err", scrubErr(err))
	return d.closeFailed(id, err)
}
