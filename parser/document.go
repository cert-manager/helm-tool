/*
Copyright 2021 The cert-manager Authors.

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
	"bytes"
	"log"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/cert-manager/helm-tool/heuristics"
	"github.com/cert-manager/helm-tool/paths"
)

const (
	TagSection  = "docs:section"
	TagIgnore   = "docs:ignore"
	TagHidden   = "docs:hidden"
	TagType     = "docs:type"
	TagDefault  = "docs:default"
	TagProperty = "docs:property"
)

type Document struct {
	Sections []Section
}

type Section struct {
	Name        string
	Description Comment
	Properties  []Property
}

type Property struct {
	Path        paths.Path
	Description Comment
	Type        Type
	Default     string
}

type Type string

const (
	TypeUnknown   Type = "unknown"
	TypeString    Type = "string"
	TypeNumber    Type = "number"
	TypeBool      Type = "bool"
	TypeTimestamp Type = "timestamp"
	TypeArray     Type = "array"
	TypeObject    Type = "object"
)

func (t Type) String() string {
	return string(t)
}

func (t Type) SchemaString() string {
	switch t {
	case TypeString, TypeNumber, TypeArray, TypeObject:
		return string(t)

	case TypeBool:
		return "boolean"

	case TypeTimestamp:
		return "string"

	default:
		return ""
	}
}

type Node struct {
	Path         paths.Path
	HeadComments []Comment
	FootComment  []Comment
	RawNode      *yaml.Node
}

func Load(filename string, includeHidden bool) (*Document, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, err
	}

	// When comments at the end of the file are separated from the content
	// before them by a blank line, the YAML decoder attaches them to the
	// document node, which loses the mapping they were indented under. A
	// trailing top-level key makes the decoder attach them to the deepest key
	// they follow instead, so decode again with one appended. This does not
	// help when that key already has a comment directly after its value: the
	// decoder then attaches later comment blocks to the top-level key, and they
	// are still documented as top-level. Files with no content go through the
	// same path, so that their commented-out properties are documented. Other
	// files keep the plain decode.
	// See https://github.com/cert-manager/helm-tool/issues/25
	if root.FootComment != "" || len(root.Content) == 0 {
		if padded, ok := decodeWithSentinel(data); ok {
			root = padded
		}
	}

	document := Document{Sections: make([]Section, 1)}
	node := Node{
		RawNode:      &root,
		HeadComments: parseComments(root.HeadComment),
		FootComment:  parseComments(root.FootComment),
	}
	// visited prevents alias cycles (CWE-674 stack overflow) and alias fan-out
	// (OOM) by stopping re-descent into any non-end node already on this walk.
	visited := map[*yaml.Node]bool{}
	err = walk(node, func(node Node) (bool, error) {
		comment := pop(&node.HeadComments)

		parseCommentsOntoDocument(node.Path.Parent(), &document, node.HeadComments)

		// If we have a comment instructing us to skip this node, obey it
		if comment.Tags.GetBool(TagIgnore) {
			return true, nil
		}

		// If we have a comment instructing us to hide this node, obey it if we are not including hidden nodes
		if comment.Tags.GetBool(TagHidden) && !includeHidden {
			return true, nil
		}

		// An end node is a node we find a property at, this is usually a scalar
		// node, but can be a map or sequence if the user uses the
		// +docs:property tag (or if they have no values).
		if !isEndNode(node, comment) {
			parseCommentsOntoDocument(node.Path.Parent(), &document, []Comment{comment})
			// Only guard recursion into children — end nodes are always safe to
			// visit multiple times (scalars have no children to cycle through).
			if visited[node.RawNode] {
				return true, nil
			}
			visited[node.RawNode] = true
			return false, nil
		}

		// With no blank line between them, a +docs:section tag and the
		// property's description arrive as one comment block. Start the
		// section here so the tag is not lost with the description.
		if comment.Tags.GetBool(TagSection) {
			document.Sections = append(document.Sections, Section{
				Name: comment.Tags.GetString(TagSection),
			})
		}

		sectionIdx := len(document.Sections) - 1
		document.Sections[sectionIdx].Properties = append(document.Sections[sectionIdx].Properties, Property{
			Path:        node.Path,
			Description: comment,
			Type:        getTypeOf(node, comment),
			Default:     getDefaultValue(node, comment),
		})

		return true, nil
	}, func(node Node) {
		// Foot comments come after the node's children in the file, so they
		// must be applied after the children have been walked.
		parseCommentsOntoDocument(node.Path.Parent(), &document, node.FootComment)
	})

	return &document, err
}

const sentinelKey = "__helm_tool_end_of_file__"

// decodeWithSentinel decodes data with a sentinel key appended to the end,
// then removes the key again. It reports false when the sentinel cannot be
// used, and the caller keeps the plain decode: UTF-16 files (which the
// decoder detects by their byte order mark) would be corrupted by the
// appended UTF-8 bytes; and when the root mapping is indented, or the file
// ends with a document end marker (... or ---), the sentinel falls outside the
// decoded document, so removeSentinel does not find it. The UTF-16 check is
// defensive: the corrupted bytes would also fail to parse or hide the
// sentinel, so the result would be the same without it.
//
// The newline is only added when the file lacks one, so a trailing keep-chomp
// block scalar (|+) does not gain an extra line.
func decodeWithSentinel(data []byte) (yaml.Node, bool) {
	var root yaml.Node
	if bytes.HasPrefix(data, []byte("\xff\xfe")) || bytes.HasPrefix(data, []byte("\xfe\xff")) {
		return root, false
	}
	padded := make([]byte, 0, len(data)+len(sentinelKey)+8)
	padded = append(padded, data...)
	if len(padded) > 0 && padded[len(padded)-1] != '\n' {
		padded = append(padded, '\n')
	}
	padded = append(padded, sentinelKey+": null\n"...)
	if err := yaml.Unmarshal(padded, &root); err != nil || !removeSentinel(&root) {
		return yaml.Node{}, false
	}
	if len(root.Content) > 0 {
		hoistTrailingSequenceComment(root.Content[0])
	}
	return root, true
}

// hoistTrailingSequenceComment handles comments at the end of the file that
// follow a block sequence. With the sentinel in place, the decoder attaches
// them to the last item of the sequence, where walk does not read them as
// comments on that item. Move them to the key that owns the sequence, which
// is where they end up when the last value is a scalar.
func hoistTrailingSequenceComment(node *yaml.Node) {
	var key *yaml.Node
	for {
		switch node.Kind {
		case yaml.MappingNode:
			n := len(node.Content)
			if n < 2 {
				return
			}
			key, node = node.Content[n-2], node.Content[n-1]
		case yaml.SequenceNode:
			if len(node.Content) == 0 {
				return
			}
			node = node.Content[len(node.Content)-1]
			if key != nil && node.FootComment != "" {
				// The item's comment comes before any already on the key.
				if key.FootComment != "" {
					key.FootComment = node.FootComment + "\n\n" + key.FootComment
				} else {
					key.FootComment = node.FootComment
				}
				node.FootComment = ""
				return
			}
		default:
			return
		}
	}
}

// removeSentinel drops the sentinel key appended by decodeWithSentinel from
// the root mapping. Comments that precede it at column 0 are moved to the
// document foot comment so they keep being treated as top-level comments.
// When the sentinel was the only key, the mapping is dropped too, so an
// empty file loads as an empty document rather than an empty property.
func removeSentinel(root *yaml.Node) bool {
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return false
	}
	mapping := root.Content[0]
	n := len(mapping.Content)
	if n < 2 || mapping.Content[n-2].Value != sentinelKey {
		return false
	}
	root.FootComment = mapping.Content[n-2].HeadComment
	mapping.Content = mapping.Content[:n-2]
	if n == 2 {
		root.Content = nil
	}
	return true
}

func parseCommentsOntoDocument(path paths.Path, document *Document, comments []Comment) {
	for _, comment := range comments {
		switch {
		case comment.Tags.GetBool(TagSection):
			document.Sections = append(document.Sections, Section{
				Name:        comment.Tags.GetString(TagSection),
				Description: comment,
			})
		case comment.Tags.GetBool(TagProperty):
			// Search for a code block in the comments, we can try and infer
			// information from it
			codeIdx := -1
			for i, segment := range comment.Segments {
				if segment.Type == heuristics.ContentTypeYaml {
					codeIdx = i
				}
			}

			parsedNode := Node{
				HeadComments: []Comment{comment},
			}

			if codeIdx != -1 {
				parsedSuccessfully := false

				codeSegment := comment.Segments[codeIdx]
				var node yaml.Node
				yaml.Unmarshal([]byte(codeSegment.String()), &node)

				// Document node
				if len(node.Content) != 0 {
					// Mapping node
					if node.Content[0].Kind == yaml.MappingNode {
						// Ensure single value
						if len(node.Content[0].Content) == 2 {
							keyNode := node.Content[0].Content[0]
							valueNode := node.Content[0].Content[1]
							parsedNode.Path = path.WithProperty(keyNode.Value)
							parsedNode.RawNode = valueNode
							parsedSuccessfully = true
						}
					}
				}

				// Remove the code block from the comment
				if parsedSuccessfully {
					newComment := Comment{Tags: comment.Tags}
					for i, segment := range comment.Segments {
						if i == codeIdx {
							continue
						}

						newComment.Segments = append(newComment.Segments, segment)
					}
					comment = newComment
				}
			}

			// If we cant calculate the path, we should warn
			name := comment.Tags.GetString(TagProperty)
			if name == "" {
				name = parsedNode.Path.String()
				if name == "" {
					log.Println("could not calculate undefined property name")
					continue

				}
			}

			path, err := paths.Parse(name)
			if err != nil {
				log.Printf("could not parse property path %q: %s\n", name, err)
				continue
			}

			sectionIdx := len(document.Sections) - 1
			document.Sections[sectionIdx].Properties = append(document.Sections[sectionIdx].Properties, Property{
				Path:        path,
				Description: comment,
				Type:        getTypeOf(parsedNode, comment),
				Default:     "",
			})
		}

	}
}

// walk calls fn for every node before its children, and after for every node
// once its children have been walked. fn can stop the walk of a branch by
// returning true.
func walk(root Node, fn func(node Node) (bool, error), after func(node Node)) error {
	defer after(root)

	stop, err := fn(root)
	if err != nil {
		return err
	}

	if stop {
		return nil
	}

	// For any node type that nests further nodes, recurse the walk function
	switch root.RawNode.Kind {
	case yaml.SequenceNode:
		for i, node := range root.RawNode.Content {
			n := Node{
				Path:         root.Path.WithIndex(i),
				HeadComments: parseComments(root.RawNode.HeadComment),
				FootComment:  parseComments(root.RawNode.FootComment),
				RawNode:      node,
			}

			if err := walk(n, fn, after); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i < len(root.RawNode.Content); i += 2 {
			keyNode := root.RawNode.Content[i]
			valueNode := root.RawNode.Content[i+1]

			n := Node{
				Path:         root.Path.WithProperty(keyNode.Value),
				HeadComments: parseComments(keyNode.HeadComment),
				FootComment:  parseComments(keyNode.FootComment),
				RawNode:      valueNode,
			}

			if err := walk(n, fn, after); err != nil {
				return err
			}
		}
	case yaml.DocumentNode:
		for _, node := range root.RawNode.Content {
			n := Node{
				Path:         root.Path,
				RawNode:      node,
				HeadComments: parseComments(node.HeadComment),
				FootComment:  parseComments(node.FootComment),
			}

			if err := walk(n, fn, after); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		n := Node{
			Path:         root.Path,
			HeadComments: parseComments(root.RawNode.HeadComment),
			FootComment:  parseComments(root.RawNode.FootComment),
			RawNode:      root.RawNode.Alias,
		}

		if err := walk(n, fn, after); err != nil {
			return err
		}
	}

	return nil
}

// isEndNode returns true if the yaml node is considered one that should
// be documented as a parameter.
//
// This could be because its a node containing a scalar value, an empty map or
// array, or the user may have used the +docs:param tag to specify the node
// as a parameter.
func isEndNode(n Node, c Comment) bool {
	switch {
	case n.RawNode.Kind == yaml.DocumentNode:
		return false
	case n.RawNode.Kind == yaml.ScalarNode:
		return true
	case c.Tags.GetBool(TagProperty):
		return true
	case n.RawNode.Kind == yaml.MappingNode:
		return len(n.RawNode.Content) == 0
	case n.RawNode.Kind == yaml.SequenceNode:
		return len(n.RawNode.Content) == 0
	default:
		return false
	}
}

func getDefaultValue(n Node, c Comment) string {
	if def := c.Tags.GetString(TagDefault); def != "" {
		return def
	}

	// "clean" the object by parsing to an object and back
	var value any
	var clone yaml.Node
	n.RawNode.Decode(&value)
	clone.Encode(&value)

	// Encode into a string
	var sb strings.Builder
	encoder := yaml.NewEncoder(&sb)
	encoder.SetIndent(2)
	encoder.Encode(clone)
	return strings.TrimSpace(sb.String())
}

// Remove the last element from a slice and
// return it
func pop[T any](s *[]T) T {
	var def T
	l := len(*s)
	if l == 0 {
		return def
	}

	v := (*s)[l-1]
	*s = (*s)[:l-1]

	return v
}

func getTypeOf(node Node, comment Comment) Type {
	if typ := comment.Tags.GetString(TagType); typ != "" {
		return Type(typ)
	}

	if node.RawNode == nil {
		return TypeUnknown
	}

	switch node.RawNode.ShortTag() {
	case "!!bool":
		return TypeBool
	case "!!str":
		return TypeString
	case "!!int":
		return TypeNumber
	case "!!float":
		return TypeNumber
	case "!!timestamp":
		return TypeTimestamp
	case "!!seq":
		return TypeArray
	case "!!map":
		return TypeObject
	default:
		return TypeUnknown
	}
}
