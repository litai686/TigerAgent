package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateFileTreeMixedSeparators mirrors the Windows runtime shape: fastwalk
// returns slash-form paths while the supplied rootPath uses the native
// backslash separator. The tree must nest correctly instead of collapsing into
// a single flat node.
func TestCreateFileTreeMixedSeparators(t *testing.T) {
	tests := []struct {
		name     string
		rootPath string
	}{
		{"windows backslash root", `C:\Users\dev\project`},
		{"slash root", `C:/Users/dev/project`},
	}

	files := []string{
		`C:/Users/dev/project/regular.txt`,
		`C:/Users/dev/project/subdir/`, // directory entry carries a trailing slash
		`C:/Users/dev/project/subdir/file.go`,
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tree := createFileTree(files, tc.rootPath)
			require.Len(t, tree, 2, "expected regular.txt and subdir at the top level")

			byName := make(map[string]*TreeNode, len(tree))
			for _, n := range tree {
				byName[n.Name] = n
			}

			require.Contains(t, byName, "regular.txt")
			require.Contains(t, byName, "subdir")

			assert.Equal(t, NodeTypeFile, byName["regular.txt"].Type)
			assert.Equal(t, NodeTypeDirectory, byName["subdir"].Type)

			require.Len(t, byName["subdir"].Children, 1)
			child := byName["subdir"].Children[0]
			assert.Equal(t, "file.go", child.Name)
			assert.Equal(t, NodeTypeFile, child.Type)
		})
	}
}

// TestCreateFileTreeEmptyRelative guards the root-only / untrimmed case so the
// loop never emits a node holding the entire absolute path.
func TestCreateFileTreeEmptyRelative(t *testing.T) {
	tree := createFileTree([]string{`C:/Users/dev/project/`}, `C:\Users\dev\project`)
	assert.Empty(t, tree, "a bare root path must not produce a node")
}
