package revision

import (
	"fmt"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/store"
)

// GCOptions configures the reachable-object collection.
type GCOptions struct {
	// DryRun only reports the number of prunable objects without deleting.
	DryRun bool
}

// GCResult summarizes a garbage-collection pass.
type GCResult struct {
	Total int // objects present
	Swept int // objects pruned (0 in dry-run)
}

// GCRun computes the set of objects reachable from every repository's snapshots
// (blob -> tree -> conflict, all content-addressed and shared globally), then
// prunes any object not reachable. It is a whole-store operation; use DryRun to
// preview. It returns counts.
func GCRun(cs *store.CentralStore, opts GCOptions) (GCResult, error) {
	var res GCResult

	repos, err := cs.List()
	if err != nil {
		return res, err
	}

	reachable := map[string]bool{}
	for _, rref := range repos {
		repo, err := cs.OpenRepo(rref)
		if err != nil {
			continue
		}
		// Gather every tree/blob/conflict reachable from each snapshot tree.
		revs, err := repo.ListRevisions()
		if err != nil {
			continue
		}
		for _, rev := range revs {
			// Collect all objects reachable from the snapshot's tree.
			if err := collectReachableFromTree(repo, rev.Hash, reachable); err != nil {
				continue
			}
		}
	}

	// Revision Requests pin snapshots that no branch necessarily points at (a
	// "from a local directory" request has no branch/fork behind it). Those
	// pinned snapshots (and their whole tree) are GC roots: pruning them would
	// destroy a live review's subject. A pinned snapshot is stored as a snapshot
	// hash; resolve it via any repo handle (snapshots are repo-scoped, so use the
	// owning repo when known, else fall back to the global first repo).
	if pinned, err := cs.ListOpenRRSnapshots(); err == nil {
		for _, hash := range pinned {
			id, herr := object.HexToID(hash)
			if herr != nil {
				continue
			}
			// Snapshots are repo-scoped; try each repo until one resolves it.
			for _, rref := range repos {
				repo, oerr := cs.OpenRepo(rref)
				if oerr != nil {
					continue
				}
				if _, serr := repo.GetSnapshot(id); serr == nil {
					_ = collectReachableFromTree(repo, id, reachable)
					break
				}
			}
		}
	}

	repo := firstRepo(cs)
	if repo == nil {
		return res, nil
	}
	// STREAM the object ids to find the UNREACHABLE set. We must NOT delete while
	// the stream cursor is open: on SQLite the single connection is held by the
	// cursor, so a delete would deadlock. Collect first (bounded batches), then
	// delete. res.Total counts every object seen.
	//
	// To bound memory, delete in chunks: accumulate up to gcDeleteChunk ids, then
	// delete them before resuming the stream — but since the stream holds the
	// connection, we instead collect ALL unreachable ids (only the DEAD set, not
	// the whole store, which is the win over ObjectIDs()).
	var dead []object.ID
	err = repo.StreamObjectIDs(func(id object.ID) bool {
		res.Total++
		if reachable[id.String()] {
			return true
		}
		dead = append(dead, id)
		return true
	})
	if err != nil {
		return res, err
	}
	if opts.DryRun {
		res.Swept = len(dead)
		return res, nil
	}
	for _, id := range dead {
		if derr := repo.DeleteObject(id); derr != nil {
			return res, fmt.Errorf("gc: delete object %s: %w", id, derr)
		}
		res.Swept++
	}
	return res, nil
}

// collectReachableFromTree loads a snapshot by hash and walks its tree,
// recording every object id (blob/tree/conflict) reachable, regardless of
// which repo it lives in (objects are global).
func collectReachableFromTree(repo *store.Repo, snapHash object.ID, reachable map[string]bool) error {
	cur, err := repo.GetSnapshot(snapHash)
	if err != nil {
		return err
	}
	return collectTreeReachable(repo, cur.TreeID, reachable)
}

// collectTreeReachable walks a tree and its nested trees/blobs/conflicts.
func collectTreeReachable(repo *store.Repo, treeID object.ID, reachable map[string]bool) error {
	if reachable[treeID.String()] {
		return nil
	}
	reachable[treeID.String()] = true
	obj, err := repo.ReadObject(treeID)
	if err != nil {
		return nil
	}
	if obj.Kind != object.KindTree || obj.Tree == nil {
		return nil
	}
	for _, e := range obj.Tree.SortedEntries() {
		reachable[e.ID.String()] = true
		if e.Kind == object.KindTree {
			if err := collectTreeReachable(repo, e.ID, reachable); err != nil {
				return err
			}
		}
	}
	return nil
}

// objectIDsGlobal lists every object present in the shared store.
func objectIDsGlobal(cs *store.CentralStore) ([]object.ID, error) {
	repos, err := cs.List()
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	repo, err := cs.OpenRepo(repos[0])
	if err != nil {
		return nil, err
	}
	return repo.ObjectIDs()
}

// firstRepo returns the first repository (for object deletion — objects are
// global so any repo handle can delete them).
func firstRepo(cs *store.CentralStore) *store.Repo {
	repos, err := cs.List()
	if err != nil || len(repos) == 0 {
		return nil
	}
	r, err := cs.OpenRepo(repos[0])
	if err != nil {
		return nil
	}
	return r
}
