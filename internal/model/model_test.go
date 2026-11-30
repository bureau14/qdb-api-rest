package model

import (
	"errors"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"pgregory.net/rapid"
)

// numbered is the schema of the test batches: one int64 column that holds
// the row numbers.
var numbered = arrow.NewSchema([]arrow.Field{{Name: "v", Type: arrow.PrimitiveTypes.Int64}}, nil)

// numberedBatch returns a batch of n rows, allocated from mem, whose
// values count up from first. The caller releases it.
func numberedBatch(mem memory.Allocator, first, n int) arrow.RecordBatch {
	b := array.NewInt64Builder(mem)
	defer b.Release()
	for i := range n {
		b.Append(int64(first + i))
	}
	col := b.NewArray()
	defer col.Release()
	return array.NewRecordBatch(numbered, []arrow.Array{col}, int64(n))
}

// lentSource returns a Batches of one numbered batch per size, numbered
// across the batches, and an error after them when err is not nil. It
// releases each batch after yield returns, as the lent sequences of
// internal/qdb and internal/olap do.
func lentSource(mem memory.Allocator, sizes []int, err error) Batches {
	return func(yield func(arrow.RecordBatch, error) bool) {
		first := 0
		for _, n := range sizes {
			rec := numberedBatch(mem, first, n)
			first += n
			more := yield(rec, nil)
			rec.Release()
			if !more {
				return
			}
		}
		if err != nil {
			yield(nil, err)
		}
	}
}

// TestRebatchCutsRowsInOrder checks that Rebatch returns every source row
// once, in order, in batches of n rows except a shorter last one, for any
// sizes of the source batches, and that it releases every buffer it
// retained or copied.
func TestRebatchCutsRowsInOrder(t *testing.T) {
	// The rows are numbered across the sources, so the values read back
	// show both the order and that no row is lost or doubled.
	//
	// 1. It draws the source batch sizes, n, and how many batches the
	//    receiver takes before it stops. A source has at least one batch,
	//    because a Batches is never empty.
	// 2. It consumes the sequence through a checked allocator and keeps the
	//    row count and the values of each batch.
	// 3. It checks that the batches hold the rows in order and are full,
	//    except a short last one.
	// 4. It checks the empty result: a source whose batches hold no rows
	//    gives one batch of no rows with the source schema.
	// 5. After the sequence ends, the checked allocator holds no bytes,
	//    which covers the copies too, because Rebatch allocates them from
	//    the same allocator.
	rapid.Check(t, func(t *rapid.T) {
		// 1. draw the sizes
		// Source batches of up to 40 rows against n of up to 16 make most
		// draws cut one source batch several times and join rows of
		// neighbouring source batches.
		sizes := rapid.SliceOfN(rapid.IntRange(0, 40), 1, 20).Draw(t, "source sizes")
		n := rapid.IntRange(1, 16).Draw(t, "n")
		// Zero means the receiver takes every batch.
		take := rapid.IntRange(0, 10).Draw(t, "batches taken")

		// 2. consume the sequence
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		var counts []int64
		var values []int64
		var schema *arrow.Schema
		for rec, err := range Rebatch(lentSource(mem, sizes, nil), n, mem) {
			if err != nil {
				t.Fatal(err)
			}
			counts = append(counts, rec.NumRows())
			values = append(values, rec.Column(0).(*array.Int64).Int64Values()...)
			schema = rec.Schema()
			if len(counts) == take {
				break
			}
		}

		// 3. check the batches
		total := 0
		for _, s := range sizes {
			total += s
		}
		// Rebatch yields ceil(total/n) batches, or one for an empty result,
		// so a receiver that takes fewer stops early. One that takes as many
		// sees the whole sequence.
		stopped := take > 0 && take < max(1, (total+n-1)/n)
		if stopped && len(counts) != take {
			t.Fatalf("sizes %v, n %d: the receiver took %d batches of %d", sizes, n, len(counts), take)
		}
		// A receiver that stopped early took only full batches. The one
		// batch of an empty result has no rows, and the empty-result check
		// below covers it.
		for i, c := range counts {
			last := i == len(counts)-1 && !stopped
			if (!last && c != int64(n)) || (last && total > 0 && (c < 1 || c > int64(n))) {
				t.Fatalf("sizes %v, n %d: batch %d has %d rows, counts %v", sizes, n, i, c, counts)
			}
		}
		for i, v := range values {
			if v != int64(i) {
				t.Fatalf("sizes %v, n %d: row %d holds %d", sizes, n, i, v)
			}
		}
		if !stopped && len(values) != total {
			t.Fatalf("sizes %v, n %d: %d rows came back of %d", sizes, n, len(values), total)
		}

		// 4. check the empty result
		if total == 0 && (len(counts) != 1 || counts[0] != 0 || !schema.Equal(numbered)) {
			t.Fatalf("sizes %v: want one empty batch of the source schema, got %v", sizes, counts)
		}

		// 5. check for leaks
		mem.AssertSize(t, 0)
	})
}

// TestRebatchSourceErrorEndsSequence checks that an error of the source
// ends the sequence as its last element, after the full batches before
// it.
func TestRebatchSourceErrorEndsSequence(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	boom := errors.New("boom")
	var counts []int64
	var got error
	// Five rows in batches of 2 make two full batches and hold the fifth
	// row back, which the error then drops.
	for rec, err := range Rebatch(lentSource(mem, []int{3, 2}, boom), 2, mem) {
		if err != nil {
			got = err
			continue
		}
		if got != nil {
			t.Fatal("a batch came after the error")
		}
		counts = append(counts, rec.NumRows())
	}
	if !errors.Is(got, boom) || !slices.Equal(counts, []int64{2, 2}) {
		t.Fatalf("want batches [2 2] then %v, got %v then %v", boom, counts, got)
	}
	mem.AssertSize(t, 0)
}
