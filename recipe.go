package main

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

const (
	recipeFormat = "vitastor-backup/files"
	maxChanged   = 100
)

type recipeHeader struct {
	Format    string   `json:"format"`
	Version   int      `json:"version"`
	Machine   string   `json:"machine"`
	Run       string   `json:"run"`
	Roots     []string `json:"roots"`
	ChunkSize int      `json:"chunk_size"`
}

type recipeEnd struct {
	Type         string   `json:"type"`
	Entries      int      `json:"entries"`
	Changed      []string `json:"changed"`
	ChangedCount int      `json:"changed_count"`
}

type chunkRef struct {
	id     chunkID
	length int
}

func (c chunkRef) MarshalJSON() ([]byte, error) { return json.Marshal([]any{c.id.String(), c.length}) }

type metadata struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Mode  uint32 `json:"mode"`
	UID   uint32 `json:"uid"`
	GID   uint32 `json:"gid"`
	Mtime int64  `json:"mtime_ns"`
}

type fileContent struct {
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
	Chunks []*chunkRef `json:"chunks"`
}

// entry is one line of the recipe. A file entry is complete once pending reaches zero.
type entry struct {
	metadata
	*fileContent
	Target  *string `json:"target,omitempty"`
	pending sync.WaitGroup
}

type recipeWriter struct {
	buffer  *bufio.Writer
	encoder *json.Encoder
	end     recipeEnd
}

func newRecipeWriter(out io.Writer, header recipeHeader) (*recipeWriter, error) {
	w := &recipeWriter{buffer: bufio.NewWriterSize(out, 1<<18), end: recipeEnd{Type: "end", Changed: []string{}}}
	w.encoder = json.NewEncoder(w.buffer)
	w.encoder.SetEscapeHTML(false)
	header.Format, header.Version, header.ChunkSize = recipeFormat, 1, chunkSize
	return w, w.encoder.Encode(header)
}

func (w *recipeWriter) add(e *entry) error {
	e.pending.Wait()
	w.end.Entries++
	return w.encoder.Encode(e)
}

func (w *recipeWriter) finish(changed []string) error {
	w.end.ChangedCount = len(changed)
	w.end.Changed = append(w.end.Changed, changed[:min(len(changed), maxChanged)]...)
	if err := w.encoder.Encode(w.end); err != nil {
		return err
	}
	return w.buffer.Flush()
}

// before is the order of a recipe: depth first, by path bytes, with "/" lower than any other byte.
func before(a, b string) bool {
	return strings.ReplaceAll(a, "/", "\x00") < strings.ReplaceAll(b, "/", "\x00")
}
