package fsext

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// BuildProjectTree returns a depth-limited, human-readable tree of the
// directory rooted at root. It reuses ListDirectory, which honours
// .gitignore, the common ignore patterns (node_modules, build artifacts,
// etc.) and build-artifact directories, so the snapshot stays focused on
// source files.
//
// The result is meant to be injected into an agent's system prompt so the
// model knows the real file layout and stops guessing non-existent paths.
// maxDepth bounds how many directory levels are walked; maxFiles bounds the
// total number of entries (the walk stops early once reached). Both exist to
// keep the snapshot small enough for limited context windows.
func BuildProjectTree(root string, maxDepth, maxFiles int) (string, error) {
	files, truncated, err := ListDirectory(root, nil, maxDepth, maxFiles)
	if err != nil {
		return "", err
	}

	rootNode := &treeNode{name: ".", children: map[string]*treeNode{}}
	for _, f := range files {
		rel := strings.TrimPrefix(filepath.ToSlash(f), filepath.ToSlash(root)+"/")
		rel = strings.TrimPrefix(rel, "/")
		// Detect the directory marker on the slash-normalized path:
		// ListDirectory appends the OS separator ("\\" on Windows), which
		// ToSlash above has already converted to "/".
		isDir := strings.HasSuffix(rel, "/")
		rel = strings.TrimSuffix(rel, "/")
		if rel == "" {
			continue
		}
		parts := strings.Split(rel, "/")
		cur := rootNode
		for i, part := range parts {
			last := i == len(parts)-1
			child, ok := cur.children[part]
			if !ok {
				child = &treeNode{name: part, children: map[string]*treeNode{}}
				cur.children[part] = child
			}
			if last {
				child.isDir = isDir
			}
			cur = child
		}
	}

	// Any node that has children is a directory, even if its own entry was
	// only ever seen as an intermediate path (e.g. when a parent dir is
	// listed before its contents).
	var markDirs func(n *treeNode)
	markDirs = func(n *treeNode) {
		if len(n.children) > 0 {
			n.isDir = true
		}
		for _, c := range n.children {
			markDirs(c)
		}
	}
	markDirs(rootNode)

	var sb strings.Builder
	sb.WriteString(".\n")
	renderTree(rootNode.children, "", &sb)

	if truncated {
		fmt.Fprintf(&sb, "\n... (tree truncated at %d entries; use the ls or glob tool to explore further)\n", maxFiles)
	}
	return sb.String(), nil
}

type treeNode struct {
	name     string
	isDir    bool
	children map[string]*treeNode
}

func renderTree(nodes map[string]*treeNode, prefix string, sb *strings.Builder) {
	keys := make([]string, 0, len(nodes))
	for k := range nodes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := nodes[keys[i]], nodes[keys[j]]
		// Directories first, then alphabetical.
		if a.isDir != b.isDir {
			return a.isDir
		}
		return keys[i] < keys[j]
	})

	for i, k := range keys {
		last := i == len(keys)-1
		connector := "├── "
		if last {
			connector = "└── "
		}
		node := nodes[k]
		name := node.name
		if node.isDir {
			name += "/"
		}
		sb.WriteString(prefix + connector + name + "\n")
		childPrefix := prefix
		if last {
			childPrefix += "    "
		} else {
			childPrefix += "│   "
		}
		renderTree(node.children, childPrefix, sb)
	}
}
