package model

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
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

// wideSchema is the schema of the batches that the tests of Rebatch under
// WeighValueBytes build: the row number, a string that starts with the row
// number, and a list of strings.
var wideSchema = arrow.NewSchema([]arrow.Field{
	{Name: "n", Type: arrow.PrimitiveTypes.Int64},
	{Name: "s", Type: arrow.BinaryTypes.String},
	{Name: "l", Type: arrow.ListOf(arrow.BinaryTypes.String)},
}, nil)

// wideRow is the drawn content of one row of a wide batch: the padding
// after the row number in its string, and the lengths of the strings in
// its list.
type wideRow struct {
	pad  int
	list []int
}

// skippedRow is the content of each row that wideBatch slices off. It
// weighs more than most drawn rows, so a measure that reads the rows
// before a slice's offset gets a wrong weight.
var skippedRow = wideRow{pad: 500, list: []int{200, 200}}

// wideBatch returns a batch of rows numbered from first, allocated from
// mem. It builds skip rows of skippedRow in front of them and slices them
// off, so the batch it returns has an offset of skip. The caller releases
// it.
func wideBatch(mem memory.Allocator, first, skip int, rows []wideRow) arrow.RecordBatch {
	nb := array.NewInt64Builder(mem)
	defer nb.Release()
	sb := array.NewStringBuilder(mem)
	defer sb.Release()
	lb := array.NewListBuilder(mem, arrow.BinaryTypes.String)
	defer lb.Release()
	vb := lb.ValueBuilder().(*array.StringBuilder)

	all := append(slices.Repeat([]wideRow{skippedRow}, skip), rows...)
	for i, r := range all {
		// The skipped rows get negative numbers, which no drawn row has.
		num := first + i - skip
		nb.Append(int64(num))
		sb.Append(strconv.Itoa(num) + ":" + strings.Repeat("x", r.pad))
		lb.Append(true)
		for _, k := range r.list {
			vb.Append(strings.Repeat("y", k))
		}
	}
	cols := []arrow.Array{nb.NewArray(), sb.NewArray(), lb.NewArray()}
	rec := array.NewRecordBatch(wideSchema, cols, int64(len(all)))
	for _, c := range cols {
		c.Release()
	}
	defer rec.Release()
	return rec.NewSlice(int64(skip), int64(len(all)))
}

// wideSource returns a Batches of one wide batch per source, numbered
// across the batches, each sliced at its offset in skips, and an error
// after them when err is not nil. It releases each batch after yield
// returns, as the lent sequences of internal/qdb and internal/olap do.
func wideSource(mem memory.Allocator, sources [][]wideRow, skips []int, err error) Batches {
	return func(yield func(arrow.RecordBatch, error) bool) {
		first := 0
		for i, rows := range sources {
			rec := wideBatch(mem, first, skips[i], rows)
			first += len(rows)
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

// byteCounter is an io.Writer that counts the bytes written to it.
type byteCounter int64

func (c *byteCounter) Write(p []byte) (int, error) {
	*c += byteCounter(len(p))
	return len(p), nil
}

// bodyBytes returns the length of the body of the IPC message that
// carries rec, as the Flight writer of DoGet encodes it. Only the tests of
// the package import the IPC writer, because the package itself knows no
// wire format. The body holds the buffers with
// their padding, without the metadata in front of them. A dictionary
// column adds only its indices, because the writer sends the dictionary's
// values in a message of their own. The writer pads a buffer of a sliced
// column to 8 bytes. It sends the buffer of a column that starts at the
// buffer's first row whole when the buffer is no longer than its used
// length rounded up to 64 bytes. The body can therefore exceed the values
// by up to 63 bytes per buffer.
func bodyBytes(t interface{ Fatal(...any) }, rec arrow.RecordBatch) int64 {
	p, err := ipc.GetRecordBatchPayload(rec)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Release()
	var c byteCounter
	// WritePayload returns the length of the metadata with its continuation
	// marker, length prefix and padding, and the counter sees the body too.
	meta, err := p.WritePayload(&c)
	if err != nil {
		t.Fatal(err)
	}
	return int64(c) - int64(meta)
}

// sum returns the total of the weights w.
func sum(w []int64) int64 {
	var total int64
	for _, x := range w {
		total += x
	}
	return total
}

// rowWeights returns WeighValueBytes of each row of rec, in row order.
func rowWeights(rec arrow.RecordBatch) []int64 {
	w := make([]int64, rec.NumRows())
	for i := range w {
		w[i] = WeighValueBytes(rec, i)
	}
	return w
}

// TestRebatchValueBytesSlicesRowsInOrder checks that Rebatch under
// WeighValueBytes returns every source row once, in order, in batches
// whose value bytes stay within max unless a batch is one row, for sliced
// sources and an error element, without copying a row and without leaking
// a buffer.
func TestRebatchValueBytesSlicesRowsInOrder(t *testing.T) {
	// The rows are numbered across the sources, so the values read back
	// show the order. The test compares the weight of each batch with the
	// body that arrow-go's IPC writer encodes for it, so the test needs no
	// copy of the Arrow layouts of its own.
	//
	// 1. It draws the rows of each source batch, the offset at which each
	//    source is sliced, max, whether an error ends the source, and how
	//    many batches the receiver takes. A row may weigh more than max, so
	//    the single-row case is drawn too.
	// 2. It consumes the sequence through a checked allocator, which at each
	//    batch holds the source's one live batch and nothing more. It
	//    records each batch's weight, body length and row numbers while the
	//    batch is lent.
	// 3. It checks the bound of each batch, the weight of each batch
	//    against its body, the order of the rows and the place of the error.
	// 4. After the sequence ends, the checked allocator holds no bytes.

	// The body holds what WeighValueBytes leaves out: one more offset in
	// each of the three offset buffers of a wide batch, and up to 63 bytes
	// after each of the six buffers that hold data, as bodyBytes says. The
	// drawn rows have no nulls, and the writer drops the bitmap of a column
	// without nulls, so the four bitmaps add nothing.
	const slack = 3*4 + 6*63
	rapid.Check(t, func(t *rapid.T) {
		// 1. draw the cells
		row := rapid.Custom(func(t *rapid.T) wideRow {
			return wideRow{
				pad:  rapid.IntRange(0, 600).Draw(t, "pad"),
				list: rapid.SliceOfN(rapid.IntRange(0, 300), 0, 4).Draw(t, "list"),
			}
		})
		sources := rapid.SliceOfN(rapid.SliceOfN(row, 0, 20), 1, 8).Draw(t, "sources")
		skips := rapid.SliceOfN(rapid.IntRange(0, 5), len(sources), len(sources)).Draw(t, "slice offsets")
		// A max of up to 2000 bytes against rows of up to about 1800 bytes
		// makes most draws cut some batches and send some rows alone.
		max := rapid.Int64Range(1, 2000).Draw(t, "max")
		var boom error
		if rapid.Bool().Draw(t, "error") {
			boom = errors.New("boom")
		}
		// Zero means the receiver takes every batch.
		take := rapid.IntRange(0, 10).Draw(t, "batches taken")

		// 2. consume the sequence
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		type seen struct {
			rows, weight, body int64
		}
		var batches []seen
		var numbers []int64
		var got error
		var held int
		// The source batch is built before yield and released after it, so
		// its bytes are all the allocator holds while the receiver reads.
		src := func(yield func(arrow.RecordBatch, error) bool) {
			for rec, err := range wideSource(mem, sources, skips, boom) {
				held = mem.CurrentAlloc()
				if !yield(rec, err) {
					return
				}
			}
		}
		for rec, err := range Rebatch(src, max, WeighValueBytes) {
			if got != nil {
				t.Fatalf("a batch came after the error %v", got)
			}
			if err != nil {
				got = err
				continue
			}
			if mem.CurrentAlloc() != held {
				t.Fatalf("%d bytes held at a batch, the source holds %d", mem.CurrentAlloc(), held)
			}
			batches = append(batches, seen{rec.NumRows(), sum(rowWeights(rec)), bodyBytes(t, rec)})
			strs := rec.Column(1).(*array.String)
			for i, n := range rec.Column(0).(*array.Int64).Int64Values() {
				// The string starts with the row number, so a string column
				// sliced apart from the number column shows here.
				if !strings.HasPrefix(strs.Value(i), strconv.FormatInt(n, 10)+":") {
					t.Fatalf("row %d holds the string %.20q", n, strs.Value(i))
				}
				numbers = append(numbers, n)
			}
			if len(batches) == take {
				break
			}
		}

		// 3. check the batches
		for i, b := range batches {
			if b.weight > max && b.rows > 1 {
				t.Fatalf("max %d: batch %d of %d rows weighs %d", max, i, b.rows, b.weight)
			}
			if b.weight > b.body || b.body-b.weight > slack {
				t.Fatalf("batch %d weighs %d in a body of %d bytes", i, b.weight, b.body)
			}
		}
		for i, n := range numbers {
			if n != int64(i) {
				t.Fatalf("row %d holds the number %d", i, n)
			}
		}
		// A receiver that got fewer batches than it would take did not break
		// out, so every row and the error came back.
		if take == 0 || len(batches) < take {
			total := 0
			for _, rows := range sources {
				total += len(rows)
			}
			if len(numbers) != total || !errors.Is(got, boom) {
				t.Fatalf("%d rows then %v came back, want %d rows then %v", len(numbers), got, total, boom)
			}
		}

		// 4. check for leaks
		mem.AssertSize(t, 0)
	})
}

// TestRebatchValueBytesBoundaries checks the boundaries of the byte cut: a
// batch whose weight equals max passes through as it is, a batch one byte
// over max is cut, a slice whose weight equals max keeps its last row, and
// a row heavier than max goes out alone.
func TestRebatchValueBytesBoundaries(t *testing.T) {
	rows := []struct {
		name string
		pads []int
		// max derives the bound from the weights of the batch's own rows,
		// so each boundary is exact whatever the sizes of the layout.
		max  func(w []int64) int64
		want []int64
		// through says that the one batch Rebatch yields is the source
		// batch itself, which a slice of all its rows is not.
		through bool
	}{
		{"weight equals max", []int{10, 10, 10}, func(w []int64) int64 { return sum(w) }, []int64{3}, true},
		{"one byte over max", []int{10, 10, 10}, func(w []int64) int64 { return sum(w) - 1 }, []int64{2, 1}, false},
		{"slice weight equals max", []int{10, 10, 10}, func(w []int64) int64 { return w[0] + w[1] }, []int64{2, 1}, false},
		{"one row heavier than max", []int{10, 1000, 10, 10}, func(w []int64) int64 { return w[1] - 1 }, []int64{1, 1, 2}, false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			var batch []wideRow
			for _, p := range r.pads {
				batch = append(batch, wideRow{pad: p})
			}
			rec := wideBatch(mem, 0, 0, batch)
			max := r.max(rowWeights(rec))
			src := func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }
			var counts []int64
			through := false
			for b, err := range Rebatch(src, max, WeighValueBytes) {
				if err != nil {
					t.Fatal(err)
				}
				counts = append(counts, b.NumRows())
				through = through || b == rec
			}
			rec.Release()
			if !slices.Equal(counts, r.want) || through != r.through {
				t.Fatalf("max %d: want batches of %v rows, the source passed through %v, got %v and %v", max, r.want, r.through, counts, through)
			}
			mem.AssertSize(t, 0)
		})
	}
}

// layoutColumn returns a column of n rows of type dt, allocated from mem,
// whose rows are the JSON values that cell returns for 0 to n-1. The
// caller releases it.
func layoutColumn(t *testing.T, mem memory.Allocator, dt arrow.DataType, n int, cell func(i int) string) arrow.Array {
	t.Helper()
	cells := make([]string, n)
	for i := range n {
		cells[i] = cell(i)
	}
	arr, _, err := array.FromJSON(mem, dt, strings.NewReader("["+strings.Join(cells, ",")+"]"))
	if err != nil {
		t.Fatalf("%s: %v", dt, err)
	}
	return arr
}

// TestWeighValueBytesTracksIPCBodyPerLayout checks, for each Arrow layout
// that the native engine or DuckDB answers, that WeighValueBytes of a
// sliced column weighs at most the IPC body the writer sends for it, and
// no less than the body minus a slack for offsets and padding. A layout
// it overstates on purpose weighs at least the body.
func TestWeighValueBytesTracksIPCBodyPerLayout(t *testing.T) {
	// The map column has the most buffers, eight, and two of them hold
	// offsets. The slack allows one more offset of up to 8 bytes, the width
	// of a large offset, per offset buffer, and the 63 bytes after each
	// buffer that bodyBytes gives as the most the writer adds. The writer
	// pads each buffer of a sliced column to 8 bytes, so it adds at most 7
	// bytes there, and the slack is an upper bound.
	const slack = 2*8 + 8*63
	// 1000 rows make an undercount of one byte per row exceed the slack.
	const rows, skip = 1000, 7
	// Strings of 0 to 12 bytes make the rows differ in size, so a measure
	// that reads the wrong rows gets a different total.
	str := func(i int) string { return `"` + strings.Repeat("s", i%13) + `"` }
	layouts := []struct {
		name string
		dt   arrow.DataType
		cell func(i int) string
		// exact is false for a layout that WeighValueBytes overstates on
		// purpose, such as a boolean, which weighs a byte per row.
		exact bool
	}{
		{"boolean", arrow.FixedWidthTypes.Boolean, func(i int) string { return strconv.FormatBool(i%3 == 0) }, false},
		{"decimal128", &arrow.Decimal128Type{Precision: 38, Scale: 2}, func(i int) string { return `"` + strconv.Itoa(i) + `.25"` }, true},
		{"large string", arrow.BinaryTypes.LargeString, str, true},
		{"large list", arrow.LargeListOf(arrow.PrimitiveTypes.Int32), func(i int) string { return "[" + strings.Repeat("1,", i%5) + "2]" }, true},
		{"fixed-size list", arrow.FixedSizeListOf(3, arrow.PrimitiveTypes.Int32), func(i int) string { return "[1,2,3]" }, true},
		{"map", arrow.MapOf(arrow.BinaryTypes.String, arrow.PrimitiveTypes.Int64), func(i int) string {
			return `[{"key":` + str(i) + `,"value":` + strconv.Itoa(i) + `}]`
		}, true},
		{"struct", arrow.StructOf(
			arrow.Field{Name: "a", Type: arrow.PrimitiveTypes.Int64},
			arrow.Field{Name: "b", Type: arrow.BinaryTypes.String},
		), func(i int) string { return `{"a":` + strconv.Itoa(i) + `,"b":` + str(i) + `}` }, true},
		{"sparse union", arrow.SparseUnionOf([]arrow.Field{
			{Name: "a", Type: arrow.PrimitiveTypes.Int64},
			{Name: "b", Type: arrow.BinaryTypes.String},
		}, []arrow.UnionTypeCode{0, 1}), func(i int) string {
			if i%2 == 0 {
				return `[0,` + strconv.Itoa(i) + `]`
			}
			return `[1,` + str(i) + `]`
		}, true},
		// The body holds only the indices, as WeighValueBytes does, so the
		// layout is exact.
		{"dictionary", &arrow.DictionaryType{IndexType: arrow.PrimitiveTypes.Int16, ValueType: arrow.BinaryTypes.String}, str, true},
	}
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			col := layoutColumn(t, mem, l.dt, rows+skip, l.cell)
			sc := arrow.NewSchema([]arrow.Field{{Name: "c", Type: l.dt}}, nil)
			full := array.NewRecordBatch(sc, []arrow.Array{col}, int64(rows+skip))
			col.Release()
			// The slice starts past the first rows, so a measure that reads
			// from the parent's first row gets other rows' sizes.
			rec := full.NewSlice(skip, rows+skip)
			full.Release()
			weight, body := sum(rowWeights(rec)), bodyBytes(t, rec)
			rec.Release()
			// An exact layout lies within the slack under the body, and a
			// layout overstated on purpose must not fall under the body.
			if (l.exact && (weight > body || weight < body-slack)) || (!l.exact && weight < body) {
				t.Fatalf("%d rows weigh %d in a body of %d bytes", rows, weight, body)
			}
			mem.AssertSize(t, 0)
		})
	}
}
