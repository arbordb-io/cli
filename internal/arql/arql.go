// Package arql runs read-only ARQL queries and prints their results.
package arql

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	arbor "github.com/arbordb-io/go-sdk"
)

// ErrWrites refuses a query that would open an episode, which records what it returned.
var ErrWrites = errors.New("this command only reads, so a query can't use episode")

// Parse compiles a query, refusing one that is not a pure read or has unbound variables.
func Parse(query string, vars map[string]string) (arbor.Query, error) {
	var bindings []arbor.Binding
	for _, name := range arbor.Variables(query) {
		v, ok := vars[strings.TrimPrefix(name, "$")]
		if !ok {
			return arbor.Query{}, fmt.Errorf("$%s has no value; give it one with --var %[1]s=...", strings.TrimPrefix(name, "$"))
		}
		bindings = append(bindings, arbor.Bind(strings.TrimPrefix(name, "$"), v))
	}
	q, err := arbor.ParseQuery(query, bindings...)
	if err != nil {
		return arbor.Query{}, err
	}
	switch {
	case q.Search != nil && q.Search.Episode != arbor.EpisodeNone,
		q.Recall != nil && (q.Recall.NewEpisode || q.Recall.Episode != arbor.EpisodeNone):
		return arbor.Query{}, ErrWrites
	}
	return q, nil
}

// Hit is one reference a query returned.
type Hit struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	// Score orders a search's hits.
	Score *float32 `json:"score,omitempty"`
	// Learned marks a recall hit that came from use rather than from a cue.
	Learned *bool `json:"learned,omitempty"`
	// Chance and BestGuess belong to a prediction.
	Chance    *float64 `json:"chance,omitempty"`
	BestGuess *bool    `json:"best_guess,omitempty"`
	Alongside *bool    `json:"alongside,omitempty"`
}

// Result is a query's answer.
type Result struct {
	Verb string `json:"verb"`
	// Status says what learning did for a recall, or how a prediction went.
	Status string `json:"status,omitempty"`
	// NotSure is true for a prediction with no best guess.
	NotSure *bool `json:"not_sure,omitempty"`
	Hits    []Hit `json:"hits"`
}

// Run sends q.
func Run(ctx context.Context, c arbor.Client, q arbor.Query) (Result, error) {
	out := Result{Verb: q.Verb, Hits: []Hit{}}
	switch {
	case q.Search != nil:
		r, err := c.Search(ctx, q.Search)
		if err != nil {
			return Result{}, err
		}
		for i := range r.Hits {
			h := &r.Hits[i]
			out.Hits = append(out.Hits, Hit{Type: h.RefType, ID: refID(h.RefID), Score: &h.Score})
		}
	case q.Recall != nil:
		r, err := c.Recall(ctx, q.Recall)
		if err != nil {
			return Result{}, err
		}
		out.Status = r.Learning.Outcome.String()
		for i := range r.Hits {
			h := &r.Hits[i]
			out.Hits = append(out.Hits, Hit{Type: h.RefType, ID: refID(h.RefID), Learned: &h.Learned})
		}
	case q.PredictShare != nil:
		r, err := c.PredictShare(ctx, q.PredictShare)
		if err != nil {
			return Result{}, err
		}
		out.Status, out.NotSure = r.Status.String(), &r.NotSure
		for i := range r.Hits {
			h := &r.Hits[i]
			out.Hits = append(out.Hits, Hit{Type: h.RefType, ID: refID(h.RefID), Chance: &h.Chance, BestGuess: &h.BestGuess, Alongside: &h.Alongside})
		}
	default:
		return Result{}, errors.New("unsupported query")
	}
	return out, nil
}

// Print writes r as a table.
func Print(w io.Writer, r Result) error {
	if len(r.Hits) == 0 {
		fmt.Fprintln(w, "No results.")
	} else {
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(t, header(r))
		for _, h := range r.Hits {
			fmt.Fprintf(t, "%s\t%s\t%s\n", Clean(h.Type), Clean(h.ID), detail(h))
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}
	if r.Status != "" {
		fmt.Fprintf(w, "Status: %s\n", r.Status)
	}
	if r.NotSure != nil && *r.NotSure {
		fmt.Fprintln(w, "Not sure: there is no best guess.")
	}
	return nil
}

func header(r Result) string {
	switch {
	case r.Hits[0].Score != nil:
		return "TYPE\tID\tSCORE"
	case r.Hits[0].Learned != nil:
		return "TYPE\tID\tFROM"
	}
	return "TYPE\tID\tCHANCE"
}

func detail(h Hit) string {
	switch {
	case h.Score != nil:
		return fmt.Sprintf("%.4f", *h.Score)
	case h.Learned != nil && *h.Learned:
		return "learned"
	case h.Learned != nil:
		return "cue"
	}
	s := fmt.Sprintf("%.3f", *h.Chance)
	if *h.BestGuess {
		s += "  best guess"
	}
	if *h.Alongside {
		s += "  alongside others"
	}
	return s
}

// refID shows a reference's ID as its owner wrote it: a UUID, text, or hex for other bytes.
func refID(b []byte) string {
	if utf8.Valid(b) && strings.IndexFunc(string(b), func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
		return string(b)
	}
	h := hex.EncodeToString(b)
	if len(b) == 16 {
		return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	}
	return "0x" + h
}

// Clean drops characters from stored text that could control the terminal.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}
