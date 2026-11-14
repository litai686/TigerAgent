package skills

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeZip(t *testing.T, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "skill.zip")
	file, err := os.Create(path)
	require.NoError(t, err)
	writer := zip.NewWriter(file)
	for name, content := range entries {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, file.Close())
	return path
}

func TestIsValidSkillName(t *testing.T) {
	valid := []string{"a", "my-skill", "skill2", "a-b-c"}
	for _, name := range valid {
		require.True(t, IsValidSkillName(name), name)
	}
	invalid := []string{"", "-a", "a-", "a--b", "a_b", "a b", "技能"}
	for _, name := range invalid {
		require.False(t, IsValidSkillName(name), name)
	}
}

func TestParseFrontmatter(t *testing.T) {
	fm := ParseFrontmatter("---\nname: my-skill\ndescription: \"hello world\"\nuser-invocable: false\n---\nbody\n")
	require.Equal(t, "my-skill", fm["name"])
	require.Equal(t, "hello world", fm["description"])
	require.Equal(t, "false", fm["user-invocable"])

	none := ParseFrontmatter("no frontmatter here")
	require.Empty(t, none)
}

func TestValidateZipTopLevelDir(t *testing.T) {
	path := writeZip(t, map[string]string{
		"my-skill/SKILL.md": "---\nname: my-skill\ndescription: does things\n---\n",
		"my-skill/run.sh":   "echo hi",
	})
	pack, err := ValidateZip(path)
	require.NoError(t, err)
	require.Equal(t, "my-skill", pack.Name)
	require.False(t, pack.NeedsWrap)
	require.Equal(t, "does things", pack.Description)
}

func TestValidateZipRootSkillMdWraps(t *testing.T) {
	path := writeZip(t, map[string]string{
		"SKILL.md":   "---\nname: flat-skill\ndescription: flat\n---\n",
		"helper.txt": "x",
	})
	pack, err := ValidateZip(path)
	require.NoError(t, err)
	require.Equal(t, "flat-skill", pack.Name)
	require.True(t, pack.NeedsWrap)
}

func TestValidateZipRejectsTraversal(t *testing.T) {
	path := writeZip(t, map[string]string{
		"../escape/SKILL.md": "---\nname: x\ndescription: y\n---\n",
	})
	_, err := ValidateZip(path)
	require.ErrorIs(t, err, ErrSkillInvalid)
}

func TestValidateZipRequiresDescription(t *testing.T) {
	path := writeZip(t, map[string]string{
		"my-skill/SKILL.md": "---\nname: my-skill\n---\n",
	})
	_, err := ValidateZip(path)
	require.ErrorIs(t, err, ErrSkillInvalid)
}

func TestInstallAndUninstall(t *testing.T) {
	root := t.TempDir()
	zipPath := writeZip(t, map[string]string{
		"my-skill/SKILL.md": "---\nname: my-skill\ndescription: does things\n---\n",
		"my-skill/notes.md": "hi",
	})

	dir, name, err := InstallZip(zipPath, root, "my-skill", false)
	require.NoError(t, err)
	require.Equal(t, "my-skill", name)
	require.FileExists(t, filepath.Join(dir, "SKILL.md"))
	require.FileExists(t, filepath.Join(dir, "notes.md"))

	// Second install without overwrite must report the exists error code.
	_, _, err = InstallZip(zipPath, root, "my-skill", false)
	require.ErrorIs(t, err, ErrSkillExists)

	// Overwrite replaces the directory.
	_, _, err = InstallZip(zipPath, root, "my-skill", true)
	require.NoError(t, err)

	listed := ScanRoots([]string{root}, "user")
	require.Len(t, listed, 1)
	require.Equal(t, "my-skill", listed[0].Name)
	require.Equal(t, "does things", listed[0].Description)
	require.True(t, listed[0].UserInvocable)
	require.NotEmpty(t, listed[0].ContentBase64)

	removed, err := Uninstall([]string{root}, "my-skill")
	require.NoError(t, err)
	require.True(t, removed)
	require.NoDirExists(t, filepath.Join(root, "my-skill"))
}

func TestWriteZipFileRejectsOverBudget(t *testing.T) {
	path := writeZip(t, map[string]string{"my-skill/SKILL.md": "0123456789"})
	archive, err := zip.OpenReader(path)
	require.NoError(t, err)
	defer archive.Close()
	var entry *zip.File
	for _, f := range archive.File {
		if f.Name == "my-skill/SKILL.md" {
			entry = f
		}
	}
	require.NotNil(t, entry)

	dest := filepath.Join(t.TempDir(), "SKILL.md")
	// 剩余预算不足时必须报错，而不是把文件截断成"看起来完整"的样子
	_, err = writeZipFile(entry, dest, 5)
	require.Error(t, err)

	written, err := writeZipFile(entry, dest, 10)
	require.NoError(t, err)
	require.EqualValues(t, 10, written)
}

func TestInstallWrappedPack(t *testing.T) {
	root := t.TempDir()
	zipPath := writeZip(t, map[string]string{
		"SKILL.md": "---\nname: flat-skill\ndescription: flat\n---\n",
	})
	dir, name, err := InstallZip(zipPath, root, "", false)
	require.NoError(t, err)
	require.Equal(t, "flat-skill", name)
	require.FileExists(t, filepath.Join(dir, "SKILL.md"))
}
