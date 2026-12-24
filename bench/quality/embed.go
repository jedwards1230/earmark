package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/jedwards1230/earmark/internal/openai"
)

const dim = openai.EmbeddingDimension

// embCache is an append-only file of document embeddings: per record a 32-byte
// key, sha256(model NUL text), then dim little-endian float32s. Only chunks
// whose text changed since the last run cost an embedding call.
type embCache struct {
	mu   sync.Mutex
	path string
	m    map[[32]byte][]float32
}

func cacheKey(model, text string) [32]byte { return sha256.Sum256([]byte(model + "\x00" + text)) }

func openCache(path string) (*embCache, error) {
	c := &embCache{path: path, m: map[[32]byte][]float32{}}
	f, err := os.Open(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(f)
	rec := make([]byte, 32+4*dim)
	for {
		if _, err := io.ReadFull(r, rec); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return c, nil // a torn tail record is ignored and re-embedded
			}
			return nil, fmt.Errorf("read embedding cache: %w", err)
		}
		var k [32]byte
		copy(k[:], rec[:32])
		v := make([]float32, dim)
		for i := range v {
			v[i] = math.Float32frombits(binary.LittleEndian.Uint32(rec[32+4*i:]))
		}
		c.m[k] = v
	}
}

func (c *embCache) get(k [32]byte) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func (c *embCache) put(keys [][32]byte, vecs [][]float32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(c.path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Clean(c.path), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	buf := make([]byte, 4)
	for i, k := range keys {
		if len(vecs[i]) != dim {
			_ = f.Close()
			return fmt.Errorf("embedding has %d dimensions, want %d", len(vecs[i]), dim)
		}
		c.m[k] = vecs[i]
		_, _ = w.Write(k[:])
		for _, x := range vecs[i] {
			binary.LittleEndian.PutUint32(buf, math.Float32bits(x))
			_, _ = w.Write(buf)
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// embedDocs returns one embedding per text, through the embed pass's own
// client call (EmbedDocuments: the model's document prefix included), for the
// texts the cache lacks, in batches of 32 with at most workers in flight.
func embedDocs(c *embCache, emb *openai.Embeddings, model string, texts []string, workers int) ([][]float32, error) {
	out := make([][]float32, len(texts))
	var missing []int
	for i, t := range texts {
		if v, ok := c.get(cacheKey(model, t)); ok {
			out[i] = v
		} else {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	fmt.Fprintf(os.Stderr, "embedding %d of %d chunks\n", len(missing), len(texts))
	const batch = 32
	jobs := make(chan []int)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		errMu.Lock()
		defer errMu.Unlock()
		if firstErr == nil {
			firstErr = err
		}
	}
	for range workers {
		wg.Go(func() {
			for idx := range jobs {
				in := make([]string, len(idx))
				keys := make([][32]byte, len(idx))
				for j, i := range idx {
					in[j] = texts[i]
					keys[j] = cacheKey(model, texts[i])
				}
				vecs, err := emb.EmbedDocuments(in)
				if err == nil && len(vecs) != len(in) {
					err = fmt.Errorf("got %d embeddings for %d texts", len(vecs), len(in))
				}
				if err == nil {
					err = c.put(keys, vecs)
				}
				if err != nil {
					fail(err)
					continue
				}
				for j, i := range idx {
					out[i] = vecs[j]
				}
			}
		})
	}
	for s := 0; s < len(missing); s += batch {
		jobs <- missing[s:min(s+batch, len(missing))]
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, fmt.Errorf("embed: %w", firstErr)
	}
	return out, nil
}
