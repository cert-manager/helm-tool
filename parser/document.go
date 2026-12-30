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
	"io"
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

	root, err := decode(data)
	if err != nil {
		return nil, err
	}

	document := Document{Sections: make([]Section, 1)}
	node := Node{
		RawNode:      root,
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

// decode decodes the first YAML document in data. A file with no content
// decodes to a document node with no children.
//
// The YAML decoder ignores indentation when it attaches the comments at the
// end of a file to nodes, so those comments are left out of the decoded bytes
// and attached by attachTrailingComments instead.
// See https://github.com/cert-manager/helm-tool/issues/25
func decode(data []byte) (*yaml.Node, error) {
	root := &yaml.Node{Kind: yaml.DocumentNode}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(root); err != nil && err != io.EOF {
		return nil, err
	}

	// With more than one document, the comments at the end of the file do not
	// belong to the first one.
	if err := decoder.Decode(&yaml.Node{}); err != io.EOF {
		return root, nil
	}

	lines := bytes.SplitAfter(data, []byte("\n"))
	start := len(lines)
	for start > 0 && (isBlank(lines[start-1]) || isComment(lines[start-1])) {
		start--
	}

	// Lines at the end of a multi-line string can look like comments. Leaving
	// those out changes the string or fails to decode, so skip past them.
	for ; start < len(lines); start++ {
		if !isComment(lines[start]) {
			continue
		}
		trimmed := &yaml.Node{Kind: yaml.DocumentNode}
		err := yaml.Unmarshal(bytes.Join(lines[:start], nil), trimmed)
		if err == nil && lastNode(trimmed).Value == lastNode(root).Value {
			attachTrailingComments(trimmed, lines[start:])
			return trimmed, nil
		}
	}

	return root, nil
}

// attachTrailingComments attaches each comment line to the last key of the
// deepest mapping whose keys start at or to the left of the comment. Comments
// to the left of every mapping are attached to the document. A blank line or a
// decrease in indentation starts a new comment block.
func attachTrailingComments(root *yaml.Node, lines [][]byte) {
	owners := []*yaml.Node{root}
	for node := root; len(node.Content) > 0 && node.Style&yaml.FlowStyle == 0; {
		if node.Kind == yaml.MappingNode {
			owners = append(owners, node.Content[len(node.Content)-2])
		}
		node = node.Content[len(node.Content)-1]
	}

	previousColumn := 0
	for _, line := range lines {
		if isBlank(line) {
			previousColumn = 0
			continue
		}

		column := bytes.IndexByte(line, '#') + 1
		owner := root
		for _, key := range owners[1:] {
			if key.Column <= column {
				owner = key
			}
		}

		if owner.FootComment != "" {
			owner.FootComment += "\n"
			if previousColumn == 0 || column < previousColumn {
				owner.FootComment += "\n"
			}
		}
		owner.FootComment += string(bytes.TrimSpace(line))
		previousColumn = column
	}
}

func isBlank(line []byte) bool {
	return len(bytes.TrimSpace(line)) == 0
}

func isComment(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(line), []byte("#"))
}

// lastNode returns the node that ends last in the file.
func lastNode(node *yaml.Node) *yaml.Node {
	for len(node.Content) > 0 {
		node = node.Content[len(node.Content)-1]
	}
	return node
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
