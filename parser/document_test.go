/*
Copyright 2026 The cert-manager Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "values-*.yaml")
	require.NoError(t, err)
	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return f.Name()
}

// Self-referential anchor must not cause a stack overflow.
func TestLoad_SelfReferentialAlias(t *testing.T) {
	path := writeTemp(t, "a: &a\n  b: *a\n")
	_, err := Load(path, false)
	// The call must return (possibly with an error) — a stack overflow is fatal
	// and would kill the test process before we reach this line.
	_ = err
}

// Scaled-down billion-laughs must not OOM.
// Uses 5 levels (10^5 = 100 000 virtual nodes) instead of 9 to keep the test
// fast while still exercising the fan-out path.
func TestLoad_BillionLaughs(t *testing.T) {
	yaml := `
a: &a [1,1,1,1,1,1,1,1,1,1]
b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]
c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]
d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]
e:    [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]
`
	path := writeTemp(t, yaml)
	_, err := Load(path, false)
	_ = err
}

// Shared anchors must not panic. Note: the visited-set means a non-scalar
// anchor's subtree is walked only at the first alias reference, so serviceB's
// properties are not documented — that trade-off is intentional.
func TestLoad_SharedAnchorDoesNotPanic(t *testing.T) {
	yaml := `
defaults: &defaults
  replicaCount: 1
  image: nginx

serviceA:
  <<: *defaults
  port: 80

serviceB:
  <<: *defaults
  port: 443
`
	path := writeTemp(t, yaml)
	doc, err := Load(path, false)
	require.NoError(t, err)
	require.NotNil(t, doc)
}

// A plain acyclic values file must parse correctly and surface its properties.
func TestLoad_SimpleValues(t *testing.T) {
	yaml := `
# -- Number of replicas
replicaCount: 1
# -- Container image
image: nginx
`
	path := writeTemp(t, yaml)
	doc, err := Load(path, false)
	require.NoError(t, err)
	require.NotEmpty(t, doc.Sections)

	var paths []string
	for _, s := range doc.Sections {
		for _, p := range s.Properties {
			paths = append(paths, p.Path.String())
		}
	}
	assert.Contains(t, paths, "replicaCount")
	assert.Contains(t, paths, "image")
}

// A scalar anchor aliased from multiple keys must surface a property at each path.
func TestLoad_ScalarAnchorAliasedTwice(t *testing.T) {
	path := writeTemp(t, "x: &s 1\ny: *s\n")
	doc, err := Load(path, false)
	require.NoError(t, err)
	require.NotEmpty(t, doc.Sections)
	var paths []string
	for _, s := range doc.Sections {
		for _, p := range s.Properties {
			paths = append(paths, p.Path.String())
		}
	}
	assert.Contains(t, paths, "x")
	assert.Contains(t, paths, "y")
}

// Missing file must return an error, not panic.
func TestLoad_MissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"), false)
	require.Error(t, err)
}

// Blank lines around a +docs:section tag must not change which properties
// belong to the section. See https://github.com/cert-manager/helm-tool/issues/341.
func TestLoad_SectionTagIgnoresSurroundingBlankLines(t *testing.T) {
	const before = "# +docs:section=CRDs\ncrds:\n  # Install the CRDs.\n  enabled: true\n"
	const after = "# The number of replicas.\nreplicaCount: 1\n"
	want := []string{"CRDs", "crds.enabled", "Main", "replicaCount"}

	for name, tag := range map[string]string{
		"blank before and after": "\n# +docs:section=Main\n\n",
		"blank after only":       "# +docs:section=Main\n\n",
		"blank before only":      "\n# +docs:section=Main\n",
		"no blank lines":         "# +docs:section=Main\n",
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Load(writeTemp(t, before+tag+after), false)
			require.NoError(t, err)

			var got []string
			for _, s := range doc.Sections {
				if s.Name != "" {
					got = append(got, s.Name)
				}
				for _, p := range s.Properties {
					got = append(got, p.Path.String())
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

func propertyPaths(doc *Document) []string {
	var paths []string
	for _, s := range doc.Sections {
		for _, p := range s.Properties {
			paths = append(paths, p.Path.String())
		}
	}
	return paths
}

// Commented-out properties at the end of the file must be nested under the
// mapping they are indented in, not treated as top-level.
// See https://github.com/cert-manager/helm-tool/issues/25
func TestLoad_TrailingCommentedPropertiesAreNested(t *testing.T) {
	yaml := `
podDisruptionBudget:
  enabled: false

  # +docs:property
  # minAvailable: 1

  # +docs:property
  # maxUnavailable: 1
`
	path := writeTemp(t, yaml)
	doc, err := Load(path, false)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"podDisruptionBudget.enabled",
		"podDisruptionBudget.minAvailable",
		"podDisruptionBudget.maxUnavailable",
	}, propertyPaths(doc))
}

// Column-0 comments at the end of the file stay top-level.
func TestLoad_TrailingTopLevelCommentedProperty(t *testing.T) {
	yaml := `
podDisruptionBudget:
  enabled: false

# +docs:property
# globalThing: 1
`
	path := writeTemp(t, yaml)
	doc, err := Load(path, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"podDisruptionBudget.enabled", "globalThing"}, propertyPaths(doc))
}

// Lines that look like comments at the end of a multi-line string are part of
// the string, not commented-out properties.
func TestLoad_TrailingStringThatLooksLikeComment(t *testing.T) {
	const comment = "\n# +docs:property\n# z: 1\n"
	for name, in := range map[string]string{
		"literal":       "a: |\n  x\n  # y\n",
		"folded":        "a: >\n  x\n\n  # y\n",
		"double quoted": "a: \"x\n  # y\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Load(writeTemp(t, in+comment), false)
			require.NoError(t, err)
			require.Equal(t, []string{"a", "z"}, propertyPaths(doc))
			plain, err := Load(writeTemp(t, in), false)
			require.NoError(t, err)
			assert.Equal(t, plain.Sections[0].Properties[0].Default, doc.Sections[0].Properties[0].Default)
			assert.Contains(t, doc.Sections[0].Properties[0].Default, "# y")
		})
	}
}

// Each trailing comment block is documented under the mapping that its
// indentation places it in, whatever comes before it.
func TestLoad_TrailingCommentsPlacedByColumn(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"less indented than the last key": {
			"a:\n  b:\n    c: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b.c", "a.y"},
		},
		"after a list of mappings": {
			"a:\n  tolerations:\n    - key: k\n      operator: Exists\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.tolerations[0].key", "a.tolerations[0].operator", "a.y"},
		},
		"inside the last list item": {
			"a:\n  - key: k\n\n    # +docs:property\n    # y: 1\n",
			[]string{"a[0].key", "a[0].y"},
		},
		"after a property mapping": {
			"a:\n  # +docs:property\n  b:\n    c: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b", "a.y"},
		},
		"after a hidden mapping": {
			"a:\n  # +docs:hidden\n  b:\n    c: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.y"},
		},
		"after an ignored mapping": {
			"a:\n  # +docs:ignore\n  b:\n    c: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.y"},
		},
		"block directly after the last value": {
			"a:\n  b: 1\n  # +docs:property\n  # x: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b", "a.x", "a.y"},
		},
		"more indented block first": {
			"a:\n  b: {}\n    # +docs:property=a.b.x\n    # x: 1\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b", "a.b.x", "a.y"},
		},
		"decrease in indentation without a blank line": {
			"a:\n  b: 1\n  # +docs:property\n  # x: 1\n# +docs:property\n# y: 1\n",
			[]string{"a.b", "a.x", "y"},
		},
		"decrease in indentation within one mapping": {
			"a:\n  b: {}\n    # +docs:property=a.b.x\n    # x: 1\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b", "a.b.x", "a.y"},
		},
		"flow mapping as the last value": {
			"a:\n  b: {\n c: 1}\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a.b.c", "a.y"},
		},
		"indented root mapping": {
			"  a:\n    b: 1\n\n    # +docs:property\n    # y: 1\n\n# +docs:property\n# z: 1\n",
			[]string{"a.b", "a.y", "z"},
		},
		"Windows line endings": {
			"a:\r\n  b: 1\r\n\r\n  # +docs:property\r\n  # y: 1\r\n",
			[]string{"a.b", "a.y"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Load(writeTemp(t, tc.in), false)
			require.NoError(t, err)
			assert.Equal(t, tc.want, propertyPaths(doc))
		})
	}
}

// UTF-16 files must still load.
func TestLoad_UTF16(t *testing.T) {
	in := "\xff\xfea\x00:\x00 \x001\x00\n\x00" // UTF-16LE with BOM: "a: 1\n"
	doc, err := Load(writeTemp(t, in), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, propertyPaths(doc))
}

// A file with no keys must load, documenting only its commented-out
// properties, not a property with an empty name.
func TestLoad_NoKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"empty file":                {"", nil},
		"only commented properties": {"# +docs:property\n# z: 1\n", []string{"z"}},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Load(writeTemp(t, tc.in), false)
			require.NoError(t, err)
			assert.Equal(t, tc.want, propertyPaths(doc))
		})
	}
}

// Commented-out properties after a document end marker are top-level.
func TestLoad_DocumentEndMarker(t *testing.T) {
	for _, marker := range []string{"...", "---"} {
		t.Run(marker, func(t *testing.T) {
			doc, err := Load(writeTemp(t, "a: 1\n"+marker+"\n# +docs:property\n# z: 1\n"), false)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"a", "z"}, propertyPaths(doc))
		})
	}
}

// Only the first document is documented, so commented-out properties in a later
// document are not added to it.
func TestLoad_CommentsInLaterDocument(t *testing.T) {
	in := "a: 1\n---\nb: 1\n\n# +docs:property\n# z: 1\n"
	doc, err := Load(writeTemp(t, in), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, propertyPaths(doc))
}

// Parse errors must report line numbers from the original file.
func TestLoad_ParseErrorLineNumber(t *testing.T) {
	_, err := Load(writeTemp(t, "a: \"unterminated\n"), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "line 2")
	assert.NotContains(t, err.Error(), "line 3")
}

// Commented-out properties at the end of the file that follow a list must
// still be documented, under the mapping they are indented in.
func TestLoad_TrailingCommentedPropertyAfterList(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []string
	}{
		"compact list": {
			"p:\n  e: false\n  labels:\n  - a\n\n  # +docs:property\n  # m: 1\n",
			[]string{"p.e", "p.labels[0]", "p.m"},
		},
		"indented list": {
			"p:\n  labels:\n    - a\n\n  # +docs:property\n  # m: 1\n",
			[]string{"p.labels[0]", "p.m"},
		},
		"flow list as last item": {
			"p:\n  a:\n    - [1, 2]\n\n  # +docs:property\n  # m: 1\n",
			[]string{"p.a[0][0]", "p.a[0][1]", "p.m"},
		},
		"top-level list": {
			"a:\n  - 1\n  - 2\n\n  # +docs:property\n  # y: 1\n",
			[]string{"a[0]", "a[1]", "y"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Load(writeTemp(t, tc.in), false)
			require.NoError(t, err)
			assert.Equal(t, tc.want, propertyPaths(doc))
		})
	}
}

// A blank line before the comments is not needed to place them.
func TestLoad_TrailingCommentWithoutBlankLine(t *testing.T) {
	in := "a:\n  # +docs:property\n  b:\n    c: 1\n  # +docs:property\n  # y: 1\n"
	doc, err := Load(writeTemp(t, in), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"a.b", "a.y"}, propertyPaths(doc))
}

// Comments after a list keep their order in the file.
func TestLoad_TrailingCommentsAfterListKeepOrder(t *testing.T) {
	in := "p:\n  labels:\n    - a\n    # +docs:property\n    # m1: 1\n\n  # +docs:property\n  # m2: 1\n"
	doc, err := Load(writeTemp(t, in), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"p.labels[0]", "p.m1", "p.m2"}, propertyPaths(doc))
}
