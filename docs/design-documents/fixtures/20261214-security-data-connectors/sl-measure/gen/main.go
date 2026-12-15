//go:build ignore

// gen writes OCSF events as typed Parquet the way the Security Lake layout
// will: columns from ocsf.AvroSchema(version, class), top level.
//
//	gen -version 1.3.0 -class 3002 -codec zstd -n 10 -account 123 -time 1797300000000 -out f.parquet
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-s3/destination/format/typedparquet"
	"github.com/conduitio/conduit-processor-ocsf-validate/ocsf"
)

func main() {
	version := flag.String("version", "1.3.0", "")
	class := flag.Int("class", 3002, "")
	codec := flag.String("codec", "zstd", "")
	n := flag.Int("n", 10, "")
	account := flag.String("account", "", "cloud.account.uid, empty for none")
	ts := flag.Int64("time", 0, "event time, unix ms")
	out := flag.String("out", "", "")
	start := flag.Int("start", 1, "first event number")
	pad := flag.Int("pad", 0, "bytes of random text in message")
	flag.Parse()
	s, err := ocsf.Load(*version)
	check(err)
	a, err := s.AvroSchema(*class)
	check(err)
	cols, err := typedparquet.CompileColumns("", []byte(a))
	check(err)
	sch := arrow.NewSchema(cols.Fields(), nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sch)
	defer b.Release()
	var tNorm, tApp time.Duration
	for i := 0; i < *n; i++ {
		ev := map[string]any{
			"class_uid": *class, "category_uid": *class / 1000, "activity_id": 1, "type_uid": *class*100 + 1,
			"severity_id": 1, "time": *ts, "status_id": 1,
			"metadata": map[string]any{
				"version": *version, "product": map[string]any{"name": "conduit-probe", "vendor_name": "conduit"},
				"uid": fmt.Sprintf("ev-%d", *start+i),
			},
			"message":  fmt.Sprintf("event %d %s", *start+i, randText(*pad)),
			"unmapped": map[string]any{"vendor.field": `{"a":[1,2,3],"b":"x"}`, "vendor.n": "42"},
		}
		if *account != "" {
			ev["cloud"] = map[string]any{"region": "us-west-1", "provider": "AWS", "account": map[string]any{"uid": *account}}
		}
		raw, _ := json.Marshal(ev)
		var sd opencdc.StructuredData
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		check(dec.Decode(&sd))
		t0 := time.Now()
		row, err := cols.Normalize(sd)
		check(err)
		t1 := time.Now()
		check(cols.Append(b.Fields(), row))
		tNorm += t1.Sub(t0)
		tApp += time.Since(t1)
	}
	t2 := time.Now()
	rec := b.NewRecordBatch()
	defer rec.Release()
	data, err := typedparquet.WriteParquet(sch, rec, typedparquet.Codec(*codec))
	check(err)
	tWrite := time.Since(t2)
	fmt.Printf("normalize %v, append %v, NewRecordBatch+WriteParquet %v\n", tNorm, tApp, tWrite)
	check(os.WriteFile(*out, data, 0o600))
	fmt.Printf("%s: %d rows, %d columns, %d bytes\n", *out, rec.NumRows(), len(sch.Fields()), len(data))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func randText(n int) string {
	const a = "abcdefghijklmnopqrstuvwxyz0123456789 "
	b := make([]byte, n)
	for i := range b {
		b[i] = a[rand.Intn(len(a))]
	}
	return string(b)
}
