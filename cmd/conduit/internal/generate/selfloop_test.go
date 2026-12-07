// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package generate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/matryer/is"
)

// TestSelfLoops_Normalisation drives SelfLoops with source and destination
// settings that spell the same resource differently, or different resources
// that look alike. Rows marked miss are loops the check cannot see offline;
// they are kept so a future improvement shows up as a changed row. Rows marked
// falseRefusal are refusals of a pipeline that would not loop; they are
// accepted, and few.
// caseInsensitiveOS is true where the default file system folds case.
var caseInsensitiveOS = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

func TestSelfLoops_Normalisation(t *testing.T) {
	const (
		kafkaSrc = "servers: localhost:9092\n          topics: orders"
		pgSrc    = "url: postgres://u:p@db.example.com:5432/shop\n          tables: orders"
	)
	for _, tc := range []struct {
		name         string
		plugin       string
		src, dst     string
		loop         bool
		miss         bool // a loop the check does not catch
		falseRefusal bool // refused although it would not loop
	}{
		// Kafka.
		{name: "same topic", plugin: "kafka", src: kafkaSrc, dst: "servers: localhost:9092\n          topic: orders", loop: true},
		{name: "destination sets no topic", plugin: "kafka", src: kafkaSrc, dst: "servers: localhost:9092", loop: true},
		{name: "no topic, servers spelled with a trailing comma", plugin: "kafka", src: kafkaSrc, dst: "servers: 'localhost:9092,'", loop: true},
		{name: "default port", plugin: "kafka", src: kafkaSrc, dst: "servers: localhost\n          topic: orders", loop: true},
		{name: "host case", plugin: "kafka", src: kafkaSrc, dst: "servers: LocalHost:9092\n          topic: orders", loop: true},
		{name: "broker order", plugin: "kafka", src: "servers: 'b:9092, a:9092'\n          topics: orders", dst: "servers: 'a:9092,b:9092'\n          topic: orders", loop: true},
		{name: "subset of the cluster", plugin: "kafka", src: "servers: 'a:9092,b:9092'\n          topics: orders", dst: "servers: a:9092\n          topic: orders", loop: true},
		{name: "topic in a list", plugin: "kafka", src: "servers: a:9092\n          topics: x, orders", dst: "servers: a:9092\n          topic: orders", loop: true},
		{name: "different topic", plugin: "kafka", src: kafkaSrc, dst: "servers: localhost:9092\n          topic: orders_copy"},
		{name: "different cluster", plugin: "kafka", src: kafkaSrc, dst: "servers: other:9092\n          topic: orders"},
		{name: "different cluster, no topic", plugin: "kafka", src: kafkaSrc, dst: "servers: other:9092"},
		{name: "different port", plugin: "kafka", src: kafkaSrc, dst: "servers: localhost:9093\n          topic: orders"},
		{name: "ip for the same host", plugin: "kafka", src: kafkaSrc, dst: "servers: 127.0.0.1:9092\n          topic: orders", loop: true, miss: true},
		// Postgres.
		{name: "same table", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: orders", loop: true},
		{name: "destination sets no table", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop", loop: true},
		{name: "postgresql scheme", plugin: "postgres", src: pgSrc, dst: "url: postgresql://u:p@db.example.com:5432/shop\n          table: orders", loop: true},
		{name: "default port", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com/shop\n          table: orders", loop: true},
		{name: "host case", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@DB.Example.com:5432/shop\n          table: orders", loop: true},
		{name: "query string", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop?sslmode=disable\n          table: orders", loop: true},
		{name: "another user", plugin: "postgres", src: pgSrc, dst: "url: postgres://w:q@db.example.com:5432/shop\n          table: orders", loop: true},
		{name: "public schema", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: public.orders", loop: true},
		{name: "unquoted case", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: ORDERS", loop: true},
		{name: "quoted case differs", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: '\"ORDERS\"'"},
		{name: "different table", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: orders_copy"},
		{name: "another schema", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: archive.orders"},
		{name: "different database", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@db.example.com:5432/archive\n          table: orders"},
		{name: "different host, no table", plugin: "postgres", src: pgSrc, dst: "url: postgres://u:p@other.example.com:5432/shop"},
		{name: "every table of the schema", plugin: "postgres", src: "url: postgres://u:p@db.example.com:5432/shop\n          tables: '*'", dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: archive", loop: true},
		{name: "star among tables", plugin: "postgres", src: "url: postgres://u:p@db.example.com:5432/shop\n          tables: 'a, *'", dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: archive", loop: true},
		{name: "star on another database", plugin: "postgres", src: "url: postgres://u:p@db.example.com:5432/shop\n          tables: '*'", dst: "url: postgres://u:p@db.example.com:5432/archive\n          table: archive"},
		{name: "key/value against url", plugin: "postgres", src: "url: host=db.example.com port=5432 dbname=shop user=u\n          tables: orders", dst: "url: postgres://u:p@db.example.com:5432/shop\n          table: orders", loop: true},
		{name: "key/value in another order", plugin: "postgres", src: "url: host=db.example.com dbname=shop\n          tables: orders", dst: "url: dbname=shop host=db.example.com\n          table: orders", loop: true},
		{name: "key/value default port and no table", plugin: "postgres", src: "url: host=DB.example.com dbname=shop\n          tables: orders", dst: "url: postgresql://db.example.com:5432/shop", loop: true},
		{name: "key/value other database", plugin: "postgres", src: "url: host=db.example.com dbname=shop\n          tables: orders", dst: "url: host=db.example.com dbname=archive\n          table: orders"},
		// File.
		{name: "same path", plugin: "file", src: "path: /tmp/x.log", dst: "path: /tmp/x.log", loop: true},
		{name: "dot segments", plugin: "file", src: "path: /tmp/x.log", dst: "path: /tmp/./y/../x.log", loop: true},
		{name: "different path", plugin: "file", src: "path: /tmp/x.log", dst: "path: /tmp/y.log"},
		{name: "case-insensitive file system", plugin: "file", src: "path: /tmp/x.log", dst: "path: /tmp/X.LOG", loop: caseInsensitiveOS, miss: !caseInsensitiveOS},
		// S3.
		{name: "same prefix", plugin: "s3", src: "aws.bucket: b\n          prefix: in/", dst: "aws.bucket: b\n          prefix: in/\n          format: json", loop: true},
		{name: "leading slash", plugin: "s3", src: "aws.bucket: b\n          prefix: data/", dst: "aws.bucket: b\n          prefix: /data/\n          format: json", loop: true},
		{name: "nested prefix", plugin: "s3", src: "aws.bucket: b\n          prefix: in/", dst: "aws.bucket: b\n          prefix: in/out/\n          format: json", loop: true},
		{name: "bucket case", plugin: "s3", src: "aws.bucket: B\n          prefix: in/", dst: "aws.bucket: b\n          prefix: in/\n          format: json", loop: true},
		{name: "different prefix", plugin: "s3", src: "aws.bucket: b\n          prefix: in/", dst: "aws.bucket: b\n          prefix: out/\n          format: json"},
		{name: "different bucket", plugin: "s3", src: "aws.bucket: b\n          prefix: in/", dst: "aws.bucket: c\n          prefix: in/\n          format: json"},
		{name: "root destination for a prefixed source", plugin: "s3", src: "aws.bucket: b\n          prefix: in/", dst: "aws.bucket: b\n          format: json", loop: true, falseRefusal: true},
	} {
		t.Run(tc.plugin+"/"+tc.name, func(t *testing.T) {
			is := is.New(t)
			got := len(SelfLoops(context.Background(), loopPipeline(tc.plugin, tc.src, tc.dst))) > 0
			switch {
			case tc.miss:
				is.True(!got) // pinned: a loop the check does not see
			default:
				is.Equal(got, tc.loop)
			}
			_ = tc.falseRefusal // documents the row; the result is the same as for a loop
		})
	}
}

// Paths are resolved: ~ and $HOME, relative paths, and symlinks of the file or
// of its directory.
func TestSelfLoops_PathsAreResolved(t *testing.T) {
	is := is.New(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	is.NoErr(err)
	t.Setenv("HOME", dir)
	realDir := filepath.Join(dir, "real")
	is.NoErr(os.Mkdir(realDir, 0o750))
	is.NoErr(os.WriteFile(filepath.Join(realDir, "x.log"), nil, 0o600))
	link := filepath.Join(dir, "link")
	is.NoErr(os.Symlink(realDir, link))
	t.Chdir(realDir)

	for name, dst := range map[string]string{
		"tilde":             "~/real/x.log",
		"$HOME":             "$HOME/real/x.log",
		"${HOME}":           "${HOME}/real/x.log",
		"relative":          "x.log",
		"symlinked dir":     filepath.Join(link, "x.log"),
		"missing in a link": filepath.Join(link, "new.log"),
	} {
		src := filepath.Join(realDir, "x.log")
		if name == "missing in a link" {
			src = filepath.Join(realDir, "new.log")
		}
		loops := SelfLoops(context.Background(), loopPipeline("file", "path: "+src, "path: "+dst))
		if len(loops) == 0 {
			t.Errorf("%s: %q and %q were not seen as the same file", name, src, dst)
		}
	}
	is.Equal(len(SelfLoops(context.Background(), loopPipeline("file", "path: "+filepath.Join(realDir, "x.log"), "path: "+filepath.Join(realDir, "y.log")))), 0)
}
