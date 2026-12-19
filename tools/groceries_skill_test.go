package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrserzhan/ah-mcp/skillsext"
)

func TestGroceriesSkill(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.md")
	own := filepath.Join(dir, "own.md")
	ownBody := "---\nname: groceries\ndescription: Private description.\n---\n# Guide\n"
	if err := os.WriteFile(plain, []byte("# Guide\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte(ownBody), 0o600); err != nil {
		t.Fatal(err)
	}

	files, err := GroceriesSkill(plain)()
	if err != nil {
		t.Fatal(err)
	}
	md := string(files["SKILL.md"])
	if !strings.HasPrefix(md, "---\nname: groceries\n") || !strings.HasSuffix(md, "# Guide\n") {
		t.Errorf("plain guide: %q", md)
	}
	if err := (&skillsext.Registry{}).Add("groceries", GroceriesSkill(plain)); err != nil {
		t.Errorf("generated frontmatter rejected: %v", err)
	}

	files, err = GroceriesSkill(own)()
	if err != nil {
		t.Fatal(err)
	}
	if string(files["SKILL.md"]) != ownBody {
		t.Errorf("guide with frontmatter changed: %q", files["SKILL.md"])
	}
}
