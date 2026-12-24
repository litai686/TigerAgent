package fsext

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

func BuildProjectTree(root string, maxDepth, maxFiles int) (string, error) {
	files, truncated, err := ListDirectory(root, nil, maxDepth, maxFiles)
	if err != nil {
		return "", err
	}

	rootNode := &treeNode{name: ".", children: map[string]*treeNode{}}
	for _, f := range files {
		rel := strings.TrimPrefix(filepath.ToSlash(f), filepath.ToSlash(root)+"/")
		rel = strings.TrimPrefix(rel, "/")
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
