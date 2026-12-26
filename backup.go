package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

const (
	uploaders     = 4
	batchBytes    = 16 << 20
	batchChunks   = 256
	openEntries   = 4096
	rememberLimit = 1 << 20
	frameHeader   = 40
	maxBatchBody  = 8 << 20
)

// finalError ends the run: trying again before the next schedule would fail the same way.
type finalError struct{ message string }

func (e *finalError) Error() string { return e.message }

type claim struct {
	Lease       string `json:"lease"`
	Document    string `json:"document"`
	Signature   string `json:"signature"`
	Domain      string `json:"domain"`
	Store       string `json:"store"`
	Key         string `json:"key"`
	EmptyDomain bool   `json:"empty_domain"`
}

type block struct {
	ref   *chunkRef
	entry *entry
	data  []byte
}

// upload is the pipeline of one run: the walker fills batches, uploaders identify, seal and send them,
// and the recipe writer records each entry once all its chunks are identified.
type upload struct {
	ctx         context.Context
	cancel      context.CancelCauseFunc
	client      *client
	sealer      *sealer
	run         string
	lease       string
	emptyDomain bool
	batch       []block
	size        int
	batches     chan []block
	entries     chan *entry
	mutex       sync.Mutex
	seen        map[chunkID]struct{}
	counts      *counters
}

type counters struct{ files, read, sent atomic.Int64 }

func (u *upload) entry(e *entry) error {
	if e.fileContent != nil {
		u.counts.files.Add(1)
	}
	select {
	case u.entries <- e:
		return nil
	default:
	}
	// The recipe writer may be waiting for chunks that are still in the open batch.
	if err := u.flush(); err != nil {
		return err
	}
	select {
	case u.entries <- e:
		return nil
	case <-u.ctx.Done():
		return context.Cause(u.ctx)
	}
}

func (u *upload) chunk(e *entry, data []byte) error {
	ref := &chunkRef{length: len(data)}
	e.Chunks = append(e.Chunks, ref)
	e.pending.Add(1)
	u.batch = append(u.batch, block{ref, e, data})
	u.size += len(data)
	u.counts.read.Add(int64(len(data)))
	if u.size+chunkSize > batchBytes || len(u.batch) == batchChunks {
		return u.flush()
	}
	return nil
}

func (u *upload) flush() error {
	if len(u.batch) == 0 {
		return nil
	}
	select {
	case u.batches <- u.batch:
		u.batch, u.size = nil, 0
		return nil
	case <-u.ctx.Done():
		return context.Cause(u.ctx)
	}
}

func (u *upload) known(id chunkID) bool {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	_, found := u.seen[id]
	return found
}

func (u *upload) remember(blocks map[chunkID][]byte) {
	u.mutex.Lock()
	defer u.mutex.Unlock()
	for id := range blocks {
		if len(u.seen) < rememberLimit {
			u.seen[id] = struct{}{}
		}
	}
}

func (u *upload) send(batch []block) error {
	fresh, order := map[chunkID][]byte{}, []string{}
	for _, b := range batch {
		b.ref.id = u.sealer.identify(b.data)
		b.entry.pending.Done()
		if _, queued := fresh[b.ref.id]; !queued && !u.known(b.ref.id) {
			fresh[b.ref.id] = b.data
			order = append(order, b.ref.id.String())
		}
	}
	if len(order) == 0 {
		return nil
	}
	missing := order
	if !u.emptyDomain {
		var reply struct {
			Missing []string `json:"missing"`
		}
		if err := u.client.call(u.ctx, "POST", "/runs/"+u.run+"/chunks/missing", u.lease, requestTimeout,
			jsonBody(map[string]any{"ids": order}), &reply); err != nil {
			return err
		}
		missing = reply.Missing
	}
	var body []byte
	for _, text := range missing {
		var id chunkID
		if count, err := hex.Decode(id[:], []byte(text)); err != nil || count != len(id) || fresh[id] == nil {
			return &finalError{"Console trả về ID khối không hợp lệ."}
		}
		sealed := u.sealer.seal(id, fresh[id])
		if len(body)+frameHeader+len(sealed) > maxBatchBody {
			if err := u.sendFrames(body); err != nil {
				return err
			}
			body = body[:0]
		}
		body = append(body, id[:]...)
		body = binary.BigEndian.AppendUint32(body, uint32(len(fresh[id])))
		body = binary.BigEndian.AppendUint32(body, uint32(len(sealed)))
		body = append(body, sealed...)
	}
	if len(body) > 0 {
		if err := u.sendFrames(body); err != nil {
			return err
		}
	}
	u.remember(fresh)
	return nil
}

func (u *upload) sendFrames(body []byte) error {
	if err := u.client.call(u.ctx, "POST", "/runs/"+u.run+"/chunks", u.lease, requestTimeout,
		bytesBody(body), &struct{}{}); err != nil {
		return err
	}
	u.counts.sent.Add(int64(len(body)))
	return nil
}

func (u *upload) work() {
	for batch := range u.batches {
		if u.ctx.Err() == nil {
			if err := u.send(batch); err != nil {
				u.cancel(err)
			}
			continue
		}
		for _, b := range batch {
			b.entry.pending.Done()
		}
	}
}

type result struct {
	Files  int64 `json:"files"`
	Size   int64 `json:"size"`
	Stored int64 `json:"stored_bytes"`
}

func backUp(ctx context.Context, c *client, id *identity, run string, claimed *claim, p *policy, tempDir string,
	counts *counters, committing func()) (*result, error) {
	master, err := base64.StdEncoding.DecodeString(claimed.Key)
	if err != nil {
		return nil, &finalError{"Console trả về khoá dữ liệu không hợp lệ."}
	}
	sealer, err := newSealer(claimed.Domain, claimed.Store, master, p.Level)
	if err != nil {
		return nil, err
	}
	recipe, err := os.CreateTemp(tempDir, "recipe-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(recipe.Name())
	defer recipe.Close()
	writer, err := newRecipeWriter(recipe, recipeHeader{Machine: id.Machine, Run: run, Roots: p.Roots})
	if err != nil {
		return nil, err
	}
	inner, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	u := &upload{ctx: inner, cancel: cancel, client: c, sealer: sealer, run: run, lease: claimed.Lease,
		emptyDomain: claimed.EmptyDomain,
		batches:     make(chan []block), entries: make(chan *entry, openEntries), seen: map[chunkID]struct{}{}, counts: counts}
	var senders, recorder sync.WaitGroup
	for range uploaders {
		senders.Go(u.work)
	}
	recorder.Go(func() {
		for e := range u.entries {
			if inner.Err() == nil {
				if err := writer.add(e); err != nil {
					cancel(err)
				}
			}
		}
	})
	w := &walker{ctx: inner, excludes: p.Excludes, out: u, view: openView(inner, p.Roots, tempDir)}
	err = w.walk(append([]string{}, p.Roots...))
	w.view.close()
	if err == nil {
		err = u.flush()
	}
	close(u.batches)
	senders.Wait()
	for _, b := range u.batch {
		b.entry.pending.Done()
	}
	close(u.entries)
	recorder.Wait()
	if err == nil {
		err = context.Cause(inner)
	}
	if err == nil {
		err = writer.finish(w.changed)
	}
	if err != nil {
		return nil, err
	}
	committing()
	done := &result{}
	err = c.call(ctx, "POST", "/runs/"+run+"/commit", claimed.Lease, commitTimeout, fileBody(recipe.Name()), done)
	return done, err
}

func fileBody(name string) func() (io.ReadCloser, int64, error) {
	return func() (io.ReadCloser, int64, error) {
		file, err := os.Open(name)
		if err != nil {
			return nil, 0, err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, 0, err
		}
		return file, info.Size(), nil
	}
}
