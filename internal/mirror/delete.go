package mirror

// Delete propagation and set purge (contracts §21.8, §21.6.2).

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
)

// takeRepair reserves one repair of the round's budget.
func (m *round) takeRepair() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.cfg.AllowRepair || m.repairs >= MaxRepairsPerRound {
		return false
	}
	m.repairs++
	return true
}

// deleteRemote deletes one object on the friend: 200 is success (the
// friend answers 200 also for an object it does not hold), anything else
// ends the round.
func (m *round) deleteRemote(ctx context.Context, typ, name string) error {
	return deleteObject(ctx, m.cfg.Client, m.cfg.RemoteURL, m.cfg.Timeouts, typ, name)
}

func deleteObject(ctx context.Context, client *http.Client, remoteURL string, t Timeouts, typ, name string) error {
	rm := &round{cfg: Config{Client: client, RemoteURL: remoteURL, Timeouts: t}}
	status, err := rm.do(ctx, http.MethodDelete, remoteURL+"/"+typ+"/"+name, nil, 0, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &HTTPError{Op: "delete " + typ + "/" + name, Status: status}
	}
	return nil
}

// SkipUnknown is Result.DeleteSkipped of a round that sent no delete
// because the friend holds objects that are neither in the local
// repository nor removed by its retention (§21.8.1 P8).
const SkipUnknown = "the friend holds objects this server did not remove"

// deleteStages runs the delete stages of a round (§21.8.2) when P3, P4
// and P8 hold; it records why not otherwise. Complete means: every upload of the
// round is done (pending is always empty here, since a failed upload ends
// the round before this stage; the check is defence in depth), nothing
// local was corrupt or vanished, and the friend holds no object damaged
// that this round left unrepaired (RemoteDamaged, or one of the right
// size beyond the repair budget).
func (m *round) deleteStages(ctx context.Context) error {
	m.mu.Lock()
	complete := len(m.pending) == 0 && len(m.res.Corrupt) == 0 && m.res.Vanished == 0 &&
		len(m.res.RemoteDamaged) == 0 && !m.unrepaired
	m.mu.Unlock()
	switch {
	case !complete:
		m.res.DeleteSkipped = "not complete"
		return nil
	case len(m.local["snapshots"]) == 0:
		m.res.DeleteSkipped = "no local snapshot"
		return nil
	case m.res.UnknownRemote > 0:
		// P8: what the friend holds beyond the local repository and its
		// prune log may be the only copy of something (and a snapshot or
		// an index among it may need the packs the prune removed here).
		m.res.DeleteSkipped = SkipUnknown
		return nil
	}
	d := deleter{
		client: m.cfg.Client, url: m.cfg.RemoteURL, timeouts: m.cfg.Timeouts,
		workers: m.cfg.Uploads, budget: m.cfg.MaxDeletes, after: m.cfg.afterDelete,
	}
	done, err := d.stages(ctx, m.extra, m.extraMore)
	m.res.Deleted += d.deleted
	m.res.DeletedBytes += d.deletedBytes
	m.res.Propagated = done && err == nil
	return err
}

// deleter runs ordered delete stages within a budget.
type deleter struct {
	client   *http.Client
	url      string
	timeouts Timeouts
	workers  int
	budget   int
	after    func(rel string)

	mu           sync.Mutex
	deleted      int
	deletedBytes int64
}

// stages deletes names by type in deleteOrder. A stage starts only when
// the earlier type has nothing left (every delete answered 200, its
// listing was not cut, the budget did not run out). done: every stage ran
// and nothing is left.
func (d *deleter) stages(ctx context.Context, names map[string]map[string]int64, more map[string]bool) (done bool, err error) {
	for _, typ := range deleteOrder {
		todo := make([]string, 0, len(names[typ]))
		for n := range names[typ] {
			todo = append(todo, n)
		}
		slices.Sort(todo)
		cut := false
		if len(todo) > d.budget {
			todo, cut = todo[:d.budget], true
		}
		if err := d.stage(ctx, typ, todo, names[typ]); err != nil {
			return false, err
		}
		d.budget -= len(todo)
		if cut || more[typ] {
			return false, nil // the next round lists again and continues
		}
	}
	return true, nil
}

// stage deletes one type's names with up to d.workers requests at once;
// the first failure stops it.
func (d *deleter) stage(ctx context.Context, typ string, todo []string, sizes map[string]int64) error {
	if len(todo) == 0 {
		return nil
	}
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	work := make(chan string)
	var wg sync.WaitGroup
	for range max(1, min(d.workers, len(todo))) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range work {
				if sctx.Err() != nil {
					return
				}
				if err := deleteObject(sctx, d.client, d.url, d.timeouts, typ, n); err != nil {
					cancel(err)
					return
				}
				d.mu.Lock()
				d.deleted++
				d.deletedBytes += sizes[n]
				d.mu.Unlock()
				if d.after != nil {
					d.after(typ + "/" + n)
				}
			}
		}()
	}
feed:
	for _, n := range todo {
		select {
		case work <- n:
		case <-sctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if err := context.Cause(sctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

// PurgeConfig configures a set purge round (§21.6.2).
type PurgeConfig struct {
	// RemoteURL is the set's URL on the friend: ".../sets/<set_id>".
	RemoteURL string
	Client    *http.Client
	Timeouts  Timeouts
	// Uploads is how many deletes run at once; 0 means DefaultUploads.
	Uploads int
	// MaxDeletes bounds the deletes; 0 means MaxDeletesPerRound.
	MaxDeletes int
	// afterDelete, if set (tests), is called after each delete.
	afterDelete func(rel string)
}

// PurgeResult is what a purge round found and did.
type PurgeResult struct {
	// Listed is the objects the friend listed at the start of the round
	// (config and locks never count).
	Listed int
	// Deleted and DeletedBytes: the deletes answered 200.
	Deleted      int
	DeletedBytes int64
	// Gone: the listing found no object left (or the set does not exist
	// there at all, Missing).
	Gone    bool
	Missing bool
}

// PurgeRound deletes every object of a set on the friend, in the order
// snapshots, index, data, keys (never config or locks), so that what is
// left is a valid restic repository after every delete. The caller
// checked that the friend holds deletes and nothing is frozen.
func PurgeRound(ctx context.Context, cfg PurgeConfig) (PurgeResult, error) {
	var res PurgeResult
	t := cfg.Timeouts.withDefaults()
	if cfg.Uploads <= 0 {
		cfg.Uploads = DefaultUploads
	}
	if cfg.MaxDeletes <= 0 {
		cfg.MaxDeletes = MaxDeletesPerRound
	}
	names := map[string]map[string]int64{}
	more := map[string]bool{}
	missing := 0
	for _, typ := range deleteOrder {
		l, err := listRemote(ctx, cfg.Client, cfg.RemoteURL, t.List, typ, nil, nil, cfg.MaxDeletes)
		if err != nil {
			return res, err
		}
		if l.missing {
			missing++
		}
		names[typ], more[typ] = l.extra, l.wantedTotal > len(l.extra)
		res.Listed += l.extraTotal
	}
	res.Missing = missing == len(deleteOrder)
	if res.Listed == 0 {
		res.Gone = true
		return res, nil
	}
	d := deleter{client: cfg.Client, url: cfg.RemoteURL, timeouts: t, workers: cfg.Uploads, budget: cfg.MaxDeletes, after: cfg.afterDelete}
	_, err := d.stages(ctx, names, more)
	res.Deleted, res.DeletedBytes = d.deleted, d.deletedBytes
	return res, err
}
