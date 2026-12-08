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
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/jackc/pgx/v5/pgconn"
)

// The self-loop check compares what a source and a destination of the same
// built-in connector point at, after normalising the spellings that name the
// same thing. It errs towards refusing: a false refusal costs a renamed
// destination, a missed loop feeds a topic, table or file back into itself.
// What it cannot see offline (a bind mount, a DNS alias for a broker, a host
// written as an IP address) it does not catch. Nor does it catch a postgres
// connection string whose sslrootcert file is missing (pgconn cannot parse it,
// so the raw text is compared) or a url with no database name (not matched
// against the default database, /<user>).

// splitList splits a comma-separated setting ("tables: a,b") into trimmed names.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// kafkaBrokers normalises a servers setting: split, trim, lower-case, default
// port 9092, sorted and de-duplicated.
func kafkaBrokers(servers string) []string {
	var out []string
	for _, b := range splitList(strings.ToLower(servers)) {
		if !strings.Contains(b, ":") {
			b += ":9092"
		}
		out = append(out, b)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// sameCluster reports whether two servers settings share a broker: a subset of
// a cluster, or the same cluster listed in another order, is the same cluster.
func sameCluster(a, b string) bool {
	x, y := kafkaBrokers(a), kafkaBrokers(b)
	if len(x) == 0 && len(y) == 0 {
		return true // neither names a broker; both are the model's omission
	}
	return slices.ContainsFunc(x, func(s string) bool { return slices.Contains(y, s) })
}

// postgresTarget normalises a postgres connection string, in URL or key/value
// form, to "host:port/database" with pgconn.ParseConfig, the parser the
// connector uses: the postgresql:// alias, a lower-case host, port 5432 by
// default, the query string, the user and the other parameters ignored. A
// string that does not parse is compared as written, lower-cased.
func postgresTarget(raw string) string {
	raw = strings.TrimSpace(raw)
	cfg, err := pgconn.ParseConfig(raw)
	if err != nil || cfg.Host == "" {
		return strings.ToLower(raw)
	}
	return strings.ToLower(cfg.Host) + ":" + strconv.Itoa(int(cfg.Port)) + "/" + cfg.Database
}

// postgresTable normalises a table name: the public schema is the default and
// is dropped, and an unquoted name folds to lower case (a quoted one keeps its
// case).
func postgresTable(name string) string {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) && len(name) >= 2 {
		return strings.Trim(name, `"`)
	}
	name = strings.TrimPrefix(strings.ToLower(name), "public.")
	return strings.Trim(name, `"`)
}

// resolvePath expands ~ and $HOME, makes the path absolute and clean, and
// resolves symlinks of the path or, when the file does not exist yet, of its
// directory.
func resolvePath(p string) string {
	p = strings.TrimSpace(p)
	if home, err := os.UserHomeDir(); err == nil {
		switch {
		case p == "~":
			p = home
		case strings.HasPrefix(p, "~/"):
			p = filepath.Join(home, p[2:])
		}
		p = os.Expand(p, func(k string) string {
			if k == "HOME" {
				return home
			}
			return "$" + k
		})
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(r, filepath.Base(p))
	}
	return p
}

// sameResource reports whether a source and a destination connector of the
// built-in set name the same thing, so the pipeline would read what it writes:
// the same kafka topic on the same cluster, the same postgres database and
// table, the same file, the same s3 bucket with one prefix inside the other. A
// kafka or postgres destination with no topic or table writes to the
// collection of each record, which is the source's topic or table, so it names
// the same resource as the source.
func sameResource(src, dst config.Connector) (string, bool) {
	srcName, _ := strings.CutPrefix(src.Plugin, builtinPrefix)
	dstName, _ := strings.CutPrefix(dst.Plugin, builtinPrefix)
	if srcName != dstName {
		return "", false
	}
	ss, ds := src.Settings, dst.Settings
	switch srcName {
	case connKafka:
		if !sameCluster(ss[keyServers], ds[keyServers]) {
			return "", false
		}
		dt := strings.TrimSpace(ds[keyTopic])
		for _, t := range splitList(ss["topics"]) {
			if dt == "" {
				return "kafka topic " + t + " (the destination sets no topic, so it writes to the topic each record came from)", true
			}
			if t == dt {
				return "kafka topic " + t, true
			}
		}
	case connPostgres:
		if postgresTarget(ss[keyURL]) != postgresTarget(ds[keyURL]) {
			return "", false
		}
		dt := postgresTable(ds[keyTable])
		for _, t := range splitList(ss["tables"]) {
			if t == "*" {
				return "postgres table * (the source reads every table of the schema, the destination's included)", true
			}
			if strings.TrimSpace(ds[keyTable]) == "" {
				return "postgres table " + t + " (the destination sets no table, so it writes to the table each record came from)", true
			}
			if postgresTable(t) == dt {
				return "postgres table " + t, true
			}
		}
	case connFile:
		sp := strings.TrimSpace(ss[keyPath])
		if sp != "" && samePath(resolvePath(sp), resolvePath(ds[keyPath])) {
			return "file " + sp, true
		}
	case connS3:
		if !strings.EqualFold(strings.TrimSpace(ss[keyAWSBucket]), strings.TrimSpace(ds[keyAWSBucket])) {
			return "", false
		}
		sp := strings.TrimPrefix(strings.TrimSpace(ss[keyPrefix]), "/")
		dp := strings.TrimPrefix(strings.TrimSpace(ds[keyPrefix]), "/")
		if strings.HasPrefix(sp, dp) || strings.HasPrefix(dp, sp) {
			return "s3 bucket " + ss[keyAWSBucket] + " with prefix " + sp, true
		}
	}
	return "", false
}

// samePath compares two resolved paths. The default file systems of darwin and
// windows are case-insensitive, so the comparison folds case there; elsewhere
// it is exact.
func samePath(a, b string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
