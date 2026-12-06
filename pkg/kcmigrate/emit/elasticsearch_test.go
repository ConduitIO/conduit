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

package emit

import (
	"net/url"
	"strings"
	"testing"
)

func TestRefuseESConnectionPart_URL(t *testing.T) {
	tests := []struct {
		in, want string // want "" means refused
	}{
		{"http://es.example:9200", "http://es.example:9200"},
		{"  https://es.example  ", "https://es.example"},
		{"es.example:9200", "http://es.example:9200"},
		{"HTTP://ES.example/", "http://ES.example"},
		{"http://10.0.0.1:9200", "http://10.0.0.1:9200"},
		{"http://[2001:db8::1]:9200", "http://[2001:db8::1]:9200"},
		{"", ""},
		{"http://a@evil.com:9200/x#", ""},
		{"http://es.example:9200@evil.com", ""},
		{"http://user:pw@es.example", ""},
		{"http://es.example#@evil.com", ""},
		{"http://es.example/?@evil.com", ""},
		{"http://es.example/x", ""},
		{"http://es.example//evil.com", ""},
		{"//evil.com", ""},
		{`http://es.example\@evil.com`, ""},
		{"http://es.example%2Fx", ""},
		{"http://es.example\n.evil.com", ""},
		{"http://es.example\x00", ""},
		{"http://es.example ", "http://es.example"}, // trimmed like Kafka Connect trims
		{"http://es .example", ""},
		{"http://es.example:0", ""},
		{"http://es.example:65536", ""},
		{"http://es.example:-1", ""},
		{"http://es.example:", "http://es.example"},
		{"http://es.example:80:90", ""},
		{"mailto:a@b", ""},
		{"file:///etc/passwd", ""},
		{"http://[::1", ""},
		{"http://-bad.example", ""},
		{"a,b", ""},
	}
	for _, tt := range tests {
		got, reason := RefuseESConnectionPart(ESPartURL, tt.in)
		if tt.want == "" {
			if reason == "" {
				t.Errorf("%q was accepted as %q", tt.in, got)
			}
			if got != "" {
				t.Errorf("%q refused but returned %q", tt.in, got)
			}
			continue
		}
		if reason != "" || got != tt.want {
			t.Errorf("%q = %q, %q; want %q", tt.in, got, reason, tt.want)
		}
	}
}

func TestRefuseESConnectionPart_Login(t *testing.T) {
	for _, tt := range []struct {
		part, in string
		refused  bool
	}{
		{ESPartUsername, "elastic", false},
		{ESPartUsername, "a@b.example", false},
		{ESPartUsername, "a%40b", false},
		{ESPartUsername, "a b", true},
		{ESPartUsername, "a\nb", true},
		{ESPartUsername, "a:b", true},
		{ESPartPassword, "p@ss word:/?#%", false},
		{ESPartPassword, "pw\nx", true},
		{ESPartPassword, "pw\x00", true},
		{"nope", "x", true},
	} {
		_, reason := RefuseESConnectionPart(tt.part, tt.in)
		if (reason != "") != tt.refused {
			t.Errorf("%s %q: reason %q, refused want %v", tt.part, tt.in, reason, tt.refused)
		}
	}
}

// FuzzRefuseESConnectionPart: whatever the input, an accepted URL is rebuilt
// from a checked scheme and host: it parses back to the same host, has no
// userinfo, path, query or fragment, and its host text is in the input.
func FuzzRefuseESConnectionPart(f *testing.F) {
	for _, s := range []string{"http://es.example:9200", "a@b", "http://a@evil.com:9200/x#", "[::1]:9200", "es:9200,es2:9200", "http://es\\@x", "%2e"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got, reason := RefuseESConnectionPart(ESPartURL, in)
		if reason != "" {
			if got != "" {
				t.Fatalf("refused %q but returned %q", in, got)
			}
			return
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("accepted %q as unparsable %q", in, got)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || strings.ContainsAny(got, "@?#\\% ") {
			t.Fatalf("accepted %q as %q", in, got)
		}
		if !strings.Contains(strings.ToLower(in), strings.ToLower(u.Hostname())) {
			t.Fatalf("accepted %q as %q: the host is not in the input", in, got)
		}
		if again, r := RefuseESConnectionPart(ESPartURL, got); r != "" || again != got {
			t.Fatalf("not idempotent: %q -> %q -> %q (%s)", in, got, again, r)
		}
	})
}
