package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Embeddings are vectors of item text (requests, specs) by the embedding
// tier's model, for finding past items like a new one. Search is exact,
// by cosine distance: legion's records number in the thousands at most.

// Neighbor is one search result.
type Neighbor struct {
	Ref      string
	Distance float64 // cosine distance: 0 is the same direction, 2 opposite
}

// PutEmbedding stores vec as the embedding of ref's kind by model,
// replacing any earlier one. textHash identifies the embedded text so a
// caller can skip re-embedding text that has not changed.
func (s *Store) PutEmbedding(kind, ref, model, textHash string, vec []float32) error {
	if len(vec) == 0 {
		return errors.New("empty embedding")
	}
	_, err := s.DB.Exec(`INSERT INTO embeddings (kind, ref, model, dims, vec, text_hash, created)
		VALUES (?, ?, ?, ?, vector32(?), ?, ?)
		ON CONFLICT (kind, ref, model) DO UPDATE SET dims = excluded.dims, vec = excluded.vec, text_hash = excluded.text_hash, created = excluded.created`,
		kind, ref, model, len(vec), vectorText(vec), textHash, Time(time.Now()))
	return err
}

// EmbeddingHash returns the text hash stored with ref's embedding, or "".
func (s *Store) EmbeddingHash(kind, ref, model string) (string, error) {
	var h string
	err := s.DB.QueryRow(`SELECT text_hash FROM embeddings WHERE kind = ? AND ref = ? AND model = ?`, kind, ref, model).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// Nearest returns up to k refs whose kind embeddings by model are closest
// to vec, nearest first, leaving out exclude (the query's own ref).
func (s *Store) Nearest(kind, model string, vec []float32, k int, exclude string) ([]Neighbor, error) {
	if len(vec) == 0 || k <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Query(`SELECT ref, vector_distance_cos(vec, vector32(?)) AS d FROM embeddings
		WHERE kind = ? AND model = ? AND dims = ? AND ref != ?
		ORDER BY d LIMIT ?`, vectorText(vec), kind, model, len(vec), exclude, k)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Neighbor
	for rows.Next() {
		var n Neighbor
		if err := rows.Scan(&n.Ref, &n.Distance); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// vectorText is vec in vector32's text form, "[1,0.5,…]".
func vectorText(vec []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
