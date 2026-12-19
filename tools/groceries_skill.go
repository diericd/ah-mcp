package tools

import (
	"bytes"
	"os"
)

// groceriesSkillFrontmatter is used when the guide file has no frontmatter of its own.
// It stays generic: the guide file is private, this repo is not.
const groceriesSkillFrontmatter = `---
name: groceries
description: Weekly Albert Heijn (ah.be) grocery run with the groceries_* tools on this server. Restocks the usuals, plans dinners, fills the open AH order and learns from delivered orders. Use when the user asks to do the groceries, fill the AH order or plan meals.
---

`

// GroceriesSkill loads the grocery guide as the "groceries" skill. A guide that
// starts with its own frontmatter is served as is.
func GroceriesSkill(promptPath string) func() (map[string][]byte, error) {
	return func() (map[string][]byte, error) {
		b, err := os.ReadFile(promptPath)
		if err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(b, []byte("---\n")) {
			b = append([]byte(groceriesSkillFrontmatter), b...)
		}
		return map[string][]byte{"SKILL.md": b}, nil
	}
}
