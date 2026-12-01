// Package usage reads the CUR 2.0 cost export (Parquet) and reports Bedrock spend per caller.
package usage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// Line is one cost export row with a caller: a model call (or a batch of them).
type Line struct {
	Principal string // line_item_iam_principal: the caller's ARN
	Owner     string // tags['iamPrincipal/owner']
	Cost      float64
	Start     time.Time
	Model     string // product['product_name'], else line_item_usage_type, else the product code
	// Region is the region the call was made from, as billed: product_region_code, else
	// product['region']; "" when the export has neither. With cross-region inference the model may
	// run elsewhere; only CloudTrail tells where.
	Region string
}

// WebSearchLabel names AgentCore rows: bedrock-admin uses AgentCore only for the web search gateway.
const WebSearchLabel = "web search (AgentCore)"

const (
	colPrincipal = "line_item_iam_principal"
	colCost      = "line_item_unblended_cost"
	colStart     = "line_item_usage_start_date"
	colUsageType = "line_item_usage_type"
	colCode      = "line_item_product_code"
	colTags      = "tags"
	colProduct   = "product"
	colRegion    = "product_region_code"
	ownerTag     = "iamPrincipal/owner"
)

// Object is one export file.
type Object struct {
	Key  string
	Size int64
	// Modified is when the file was last written: AWS rewrites a month's files on each refresh.
	Modified time.Time
}

// Source lists and opens a month's export files.
type Source interface {
	List(ctx context.Context, month string) ([]Object, error)
	Open(ctx context.Context, o Object) (io.ReaderAt, error)
	Where(month string) string
}

// S3API is the part of the S3 client the reader uses.
type S3API interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// S3Source reads s3://Bucket/Prefix/data/BILLING_PERIOD=YYYY-MM/*.parquet, where Prefix is
// <prefix>/<export name>.
type S3Source struct {
	S3     S3API
	Bucket string
	Prefix string
}

func (s *S3Source) dir(month string) string {
	return strings.Trim(s.Prefix, "/") + "/data/BILLING_PERIOD=" + month + "/"
}

func (s *S3Source) Where(month string) string { return "s3://" + s.Bucket + "/" + s.dir(month) }

func (s *S3Source) List(ctx context.Context, month string) ([]Object, error) {
	var out []Object
	p := s3.NewListObjectsV2Paginator(s.S3, &s3.ListObjectsV2Input{Bucket: aws.String(s.Bucket), Prefix: aws.String(s.dir(month))})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			if k := aws.ToString(o.Key); strings.HasSuffix(k, ".parquet") {
				out = append(out, Object{Key: k, Size: aws.ToInt64(o.Size), Modified: aws.ToTime(o.LastModified)})
			}
		}
	}
	return out, nil
}

func (s *S3Source) Open(ctx context.Context, o Object) (io.ReaderAt, error) {
	return &rangeReader{ctx: ctx, s3: s.S3, bucket: s.Bucket, key: o.Key}, nil
}

// rangeReader reads byte ranges with GET requests, so only the footer and the needed columns are
// downloaded.
type rangeReader struct {
	ctx         context.Context
	s3          S3API
	bucket, key string
}

func (r *rangeReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	out, err := r.s3.GetObject(r.ctx, &s3.GetObjectInput{
		Bucket: aws.String(r.bucket), Key: aws.String(r.key),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", off, off+int64(len(p))-1)),
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = out.Body.Close() }()
	n, err := io.ReadFull(out.Body, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

// DirSource reads Dir/data/BILLING_PERIOD=YYYY-MM/*.parquet (a local copy of the export).
type DirSource struct{ Dir string }

func (d DirSource) dir(month string) string {
	return filepath.Join(d.Dir, "data", "BILLING_PERIOD="+month)
}

func (d DirSource) Where(month string) string { return d.dir(month) }

func (d DirSource) List(_ context.Context, month string) ([]Object, error) {
	paths, err := filepath.Glob(filepath.Join(d.dir(month), "*.parquet"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out []Object
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		out = append(out, Object{Key: p, Size: st.Size(), Modified: st.ModTime()})
	}
	return out, nil
}

func (d DirSource) Open(_ context.Context, o Object) (io.ReaderAt, error) {
	b, err := os.ReadFile(o.Key)
	if err != nil {
		return nil, err
	}
	return strings.NewReader(string(b)), nil
}

// ReadMonth calls fn for every row with a caller in the month's export files and returns the
// number of files read.
func ReadMonth(ctx context.Context, src Source, month string, fn func(Line)) (int, error) {
	e, err := ReadExport(ctx, src, month, fn)
	return e.Files, err
}

// Export is what ReadExport read of a month's cost export.
type Export struct {
	Files int
	// Written is when AWS last wrote one of the files (zero without files): how fresh the export
	// is, whatever the spend in it.
	Written time.Time
	// Rows is how many rows the files have, with a caller or not.
	Rows int64
}

// ReadExport is ReadMonth, also returning when the export was last written.
func ReadExport(ctx context.Context, src Source, month string, fn func(Line)) (Export, error) {
	objs, err := src.List(ctx, month)
	if err != nil {
		return Export{}, err
	}
	var e Export
	for _, o := range objs {
		r, err := src.Open(ctx, o)
		if err != nil {
			return Export{}, err
		}
		n, err := readFile(r, o.Size, fn)
		if err != nil {
			return Export{}, fmt.Errorf("%s: %w", o.Key, err)
		}
		e.Rows += n
		if o.Modified.After(e.Written) {
			e.Written = o.Modified
		}
	}
	e.Files = len(objs)
	return e, nil
}

// ReadFile calls fn for every row of one Parquet file that has a caller (line_item_iam_principal).
// It reads only the columns it needs, one row group and one page at a time.
func ReadFile(r io.ReaderAt, size int64, fn func(Line)) error {
	_, err := readFile(r, size, fn)
	return err
}

// readFile is ReadFile, also returning the rows it scanned.
//
// Memory follows the rows with a caller, not the file: the export holds every service's lines, so
// it reads the caller column first and, from the other columns, keeps only those rows' values, a
// page at a time. Of a map column it keeps only the entries it looks up, and repeated strings
// (ARNs, models, regions) are kept once.
func readFile(r io.ReaderAt, size int64, fn func(Line)) (int64, error) {
	f, err := parquet.OpenFile(r, size, parquet.SkipPageIndex(true), parquet.SkipBloomFilters(true), parquet.ReadBufferSize(1<<20))
	if err != nil {
		return 0, err
	}
	schema := f.Schema()
	need := func(name string) (parquet.LeafColumn, error) {
		leaf, ok := schema.Lookup(name)
		if !ok {
			return leaf, fmt.Errorf("column %s not found; is this a CUR 2.0 export?", name)
		}
		return leaf, nil
	}
	principal, err := need(colPrincipal)
	if err != nil {
		return 0, err
	}
	cost, err := need(colCost)
	if err != nil {
		return 0, err
	}
	start, err := need(colStart)
	if err != nil {
		return 0, err
	}
	usageType, hasUsageType := schema.Lookup(colUsageType)
	code, hasCode := schema.Lookup(colCode)
	tagK, tagV, hasTags := mapLeaves(schema, colTags)
	prodK, prodV, hasProduct := mapLeaves(schema, colProduct)
	region, hasRegion := schema.Lookup(colRegion)
	startConv := timeConverter(start)
	in := interner{}

	var scanned int64
	for _, rg := range f.RowGroups() {
		scanned += rg.NumRows()
		chunks := rg.ColumnChunks()
		chunk := func(leaf parquet.LeafColumn) parquet.ColumnChunk { return chunks[leaf.ColumnIndex] }
		rows, arns, err := callers(chunk(principal), principal, in)
		if err != nil {
			return scanned, err
		}
		if len(rows) == 0 {
			continue
		}
		lines := make([]Line, len(rows))
		for k, arn := range arns {
			lines[k].Principal = arn
		}
		err = firstValues(chunk(cost), rows, func(k int, v parquet.Value) { lines[k].Cost = num(v, cost) })
		if err == nil {
			err = firstValues(chunk(start), rows, func(k int, v parquet.Value) { lines[k].Start = startConv(v) })
		}
		strs := func(leaf parquet.LeafColumn) ([]string, error) {
			out := make([]string, len(rows))
			return out, firstValues(chunk(leaf), rows, func(k int, v parquet.Value) { out[k] = in.str(v, leaf) })
		}
		var ut, pc, rc []string
		var owner, prod [][]string
		if err == nil && hasRegion {
			rc, err = strs(region)
		}
		if err == nil && hasUsageType {
			ut, err = strs(usageType)
		}
		if err == nil && hasCode {
			pc, err = strs(code)
		}
		if err == nil && hasTags {
			owner, err = mapValues(chunk(tagK), chunk(tagV), tagK, tagV, rows, in, ownerTag)
		}
		if err == nil && hasProduct {
			prod, err = mapValues(chunk(prodK), chunk(prodV), prodK, prodV, rows, in, "product_name", "region")
		}
		if err != nil {
			return scanned, err
		}
		for k := range lines {
			l := &lines[k]
			if hasTags {
				l.Owner = owner[0][k]
			}
			if hasRegion {
				l.Region = rc[k]
			}
			if hasProduct {
				l.Model = prod[0][k]
				if l.Region == "" {
					l.Region = prod[1][k]
				}
			}
			if l.Model == "" && hasUsageType {
				l.Model = ut[k]
			}
			if hasCode && strings.Contains(strings.ToLower(pc[k]), "agentcore") {
				l.Model = WebSearchLabel
			}
			if l.Model == "" && hasCode {
				l.Model = pc[k]
			}
			fn(*l)
		}
	}
	return scanned, nil
}

func mapLeaves(s *parquet.Schema, name string) (k, v parquet.LeafColumn, ok bool) {
	var kp, vp []string
	for _, path := range s.Columns() {
		if len(path) == 3 && path[0] == name {
			switch path[2] {
			case "key":
				kp = path
			case "value":
				vp = path
			}
		}
	}
	if kp == nil || vp == nil {
		return k, v, false
	}
	k, ok1 := s.Lookup(kp...)
	v, ok2 := s.Lookup(vp...)
	return k, v, ok1 && ok2
}

// callers returns the rows of a column chunk (indexes in the row group, ascending) that have a
// caller, and their callers, reading it a page at a time.
// callers returns the rows of a row group (ascending indexes) that have a caller, and their ARNs.
func callers(cc parquet.ColumnChunk, leaf parquet.LeafColumn, in interner) (rows []int, arns []string, err error) {
	row := -1
	err = eachValue(cc, func(v parquet.Value) bool {
		if v.RepetitionLevel() == 0 {
			row++
			if s := in.str(v, leaf); s != "" {
				rows, arns = append(rows, row), append(arns, s)
			}
		}
		return true
	})
	return rows, arns, err
}

// rowValues calls fn(k, j, v) for the j-th value of row rows[k] (rows: ascending indexes in the
// row group), nulls included so map keys and values stay aligned. v is valid only during the call.
// It stops reading after the last row.
func rowValues(cc parquet.ColumnChunk, rows []int, fn func(k, j int, v parquet.Value)) error {
	if len(rows) == 0 {
		return nil
	}
	row, k, j := -1, 0, 0
	return eachValue(cc, func(v parquet.Value) bool {
		if v.RepetitionLevel() == 0 {
			row, j = row+1, 0
			for k < len(rows) && rows[k] < row {
				k++
			}
			if k == len(rows) {
				return false
			}
		} else {
			j++
		}
		if rows[k] == row {
			fn(k, j, v)
		}
		return true
	})
}

// firstValues calls fn with each row's first value; a row without one gets none.
func firstValues(cc parquet.ColumnChunk, rows []int, fn func(k int, v parquet.Value)) error {
	return rowValues(cc, rows, func(k, j int, v parquet.Value) {
		if j == 0 {
			fn(k, v)
		}
	})
}

// mapValues looks up keys in a map column for rows: out[w][k] is row rows[k]'s value of want[w]
// ("" without one). It reads the keys, noting where each wanted key is, then takes only those
// values, so nothing else of the map is kept.
func mapValues(kc, vc parquet.ColumnChunk, kl, vl parquet.LeafColumn, rows []int, in interner, want ...string) ([][]string, error) {
	at := make([][]int32, len(want))
	out := make([][]string, len(want))
	for w := range want {
		at[w] = make([]int32, len(rows))
		for k := range at[w] {
			at[w][k] = -1
		}
		out[w] = make([]string, len(rows))
	}
	err := rowValues(kc, rows, func(k, j int, v parquet.Value) {
		if !defined(v, kl) {
			return
		}
		for w, key := range want {
			if at[w][k] < 0 && string(v.ByteArray()) == key {
				at[w][k] = int32(j)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	err = rowValues(vc, rows, func(k, j int, v parquet.Value) {
		for w := range want {
			if at[w][k] == int32(j) {
				out[w][k] = in.str(v, vl)
			}
		}
	})
	return out, err
}

// interner keeps one copy of each string: an export repeats the same ARNs, models and regions.
type interner map[string]string

func (in interner) str(v parquet.Value, leaf parquet.LeafColumn) string {
	if !defined(v, leaf) {
		return ""
	}
	b := v.ByteArray()
	if s, ok := in[string(b)]; ok {
		return s
	}
	s := string(b)
	in[s] = s
	return s
}

// eachValue calls fn for every value of a column chunk, in order, one page in memory at a time,
// until fn returns false. The values are valid only during the call (Clone to keep one).
func eachValue(cc parquet.ColumnChunk, fn func(parquet.Value) bool) error {
	pages := cc.Pages()
	defer func() { _ = pages.Close() }()
	buf := make([]parquet.Value, 1024)
	for {
		page, err := pages.ReadPage()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		more, err := eachPageValue(page, buf, fn)
		parquet.Release(page)
		if err != nil || !more {
			return err
		}
	}
}

func eachPageValue(page parquet.Page, buf []parquet.Value, fn func(parquet.Value) bool) (bool, error) {
	vr := page.Values()
	for {
		n, err := vr.ReadValues(buf)
		for _, v := range buf[:n] {
			if !fn(v) {
				return false, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func defined(v parquet.Value, leaf parquet.LeafColumn) bool {
	return !v.IsNull() && v.DefinitionLevel() == leaf.MaxDefinitionLevel
}

func num(v parquet.Value, leaf parquet.LeafColumn) float64 {
	if !defined(v, leaf) {
		return 0
	}
	switch v.Kind() {
	case parquet.Double:
		return v.Double()
	case parquet.Float:
		return float64(v.Float())
	case parquet.ByteArray, parquet.FixedLenByteArray:
		f, _ := strconv.ParseFloat(string(v.ByteArray()), 64)
		return f
	case parquet.Int64:
		return float64(v.Int64())
	case parquet.Int32:
		return float64(v.Int32())
	}
	return 0
}

// timeConverter reads timestamps stored as INT64 (with any unit), INT96 or strings.
func timeConverter(leaf parquet.LeafColumn) func(parquet.Value) time.Time {
	unit := time.Duration(0)
	if lt := leaf.Node.Type().LogicalType(); lt != nil {
		if ts, ok := lt.Value.(*format.TimestampType); ok && ts.Unit.Value != nil {
			unit = ts.Unit.Value.Duration()
		}
	}
	return func(v parquet.Value) time.Time {
		if !defined(v, leaf) {
			return time.Time{}
		}
		switch v.Kind() {
		case parquet.Int64:
			n := v.Int64()
			u := unit
			if u == 0 { // no annotation: guess from the magnitude
				switch {
				case n > 1e17:
					u = time.Nanosecond
				case n > 1e14:
					u = time.Microsecond
				default:
					u = time.Millisecond
				}
			}
			return time.Unix(0, n*int64(u)).UTC()
		case parquet.Int96:
			i := v.Int96()
			nanos := binary.LittleEndian.Uint64([]byte{
				byte(i[0]), byte(i[0] >> 8), byte(i[0] >> 16), byte(i[0] >> 24),
				byte(i[1]), byte(i[1] >> 8), byte(i[1] >> 16), byte(i[1] >> 24)})
			days := int64(i[2]) - 2440588 // Julian day of 1970-01-01
			return time.Unix(days*86400, int64(nanos)).UTC()
		case parquet.ByteArray:
			s := string(v.ByteArray())
			for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
				if t, err := time.Parse(layout, s); err == nil {
					return t.UTC()
				}
			}
		}
		return time.Time{}
	}
}
