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

// TestRebatchSlicesRowsInOrder checks that Rebatch returns every source
// row once, in order, in batches of at most n rows, for any sizes of the
// source batches, without copying a row and without leaking a buffer.
func TestRebatchSlicesRowsInOrder(t *testing.T) {
	// The rows are numbered across the sources, so the values read back
	// show both the order and that no row is lost or doubled.
	//
	// 1. It draws the source batch sizes, n, and how many batches the
	//    receiver takes before it stops. A source has at least one batch,
	//    because a Batches is never empty.
	// 2. It consumes the sequence through a checked allocator. At each
	//    batch the allocator holds the source's one live batch and nothing
	//    more, which shows that no row was copied.
	// 3. It checks that no batch has more than n rows and that the values
	//    count up from 0, all of them when the receiver read to the end.
	// 4. After the sequence ends, the checked allocator holds no bytes.
	rapid.Check(t, func(t *rapid.T) {
		// 1. draw the sizes
		// Source batches of up to 40 rows against n of up to 16 make most
		// draws cut some source batches and pass others through.
		sizes := rapid.SliceOfN(rapid.IntRange(0, 40), 1, 20).Draw(t, "source sizes")
		n := rapid.IntRange(1, 16).Draw(t, "n")
		// Zero means the receiver takes every batch.
		take := rapid.IntRange(0, 10).Draw(t, "batches taken")

		// 2. consume the sequence
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		var counts []int64
		var values []int64
		var held int
		// The source batch is built before yield and released after it, so
		// its bytes are all the allocator holds while the receiver reads.
		src := func(yield func(arrow.RecordBatch, error) bool) {
			for rec, err := range lentSource(mem, sizes, nil) {
				held = mem.CurrentAlloc()
				if !yield(rec, err) {
					return
				}
			}
		}
		for rec, err := range Rebatch(src, int64(n), WeighOne) {
			if err != nil {
				t.Fatal(err)
			}
			if mem.CurrentAlloc() != held {
				t.Fatalf("sizes %v, n %d: %d bytes held at a batch, the source holds %d", sizes, n, mem.CurrentAlloc(), held)
			}
			counts = append(counts, rec.NumRows())
			values = append(values, rec.Column(0).(*array.Int64).Int64Values()...)
			if len(counts) == take {
				break
			}
		}

		// 3. check the batches
		for i, c := range counts {
			if c > int64(n) {
				t.Fatalf("sizes %v, n %d: batch %d has %d rows", sizes, n, i, c)
			}
		}
		for i, v := range values {
			if v != int64(i) {
				t.Fatalf("sizes %v, n %d: row %d holds %d", sizes, n, i, v)
			}
		}
		// A receiver that got fewer batches than it would take did not break
		// out, so every row came back.
		total := 0
		for _, s := range sizes {
			total += s
		}
		if (take == 0 || len(counts) < take) && len(values) != total {
			t.Fatalf("sizes %v, n %d: %d rows came back of %d", sizes, n, len(values), total)
		}

		// 4. check for leaks
		mem.AssertSize(t, 0)
	})
}

// TestRebatchSourceErrorEndsSequence checks that an error of the source
// reaches the receiver after the batches before it, as the last element.
func TestRebatchSourceErrorEndsSequence(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	boom := errors.New("boom")
	var counts []int64
	var got error
	// A batch of 3 rows is cut into 2 and 1, and a batch of 2 fits.
	for rec, err := range Rebatch(lentSource(mem, []int{3, 2}, boom), 2, WeighOne) {
		if err != nil {
			got = err
			continue
		}
		if got != nil {
			t.Fatal("a batch came after the error")
		}
		counts = append(counts, rec.NumRows())
	}
	if !errors.Is(got, boom) || !slices.Equal(counts, []int64{2, 1, 2}) {
		t.Fatalf("want batches [2 1 2] then %v, got %v then %v", boom, counts, got)
	}
	mem.AssertSize(t, 0)
}
