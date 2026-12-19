package groceries

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
)

var slugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Recipe is one stored recipe.
type Recipe struct {
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	MealID    *int64 `json:"meal_id,omitempty"`
	Markdown  string `json:"markdown,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// SaveRecipe inserts or replaces a recipe. mealID 0 leaves meal_id empty.
func (s *Store) SaveRecipe(ctx context.Context, slug, title, markdown string, mealID int64) error {
	if !slugRe.MatchString(slug) {
		return usage("slug must be kebab-case (a-z, 0-9, -), got %q", slug)
	}
	if title == "" || markdown == "" {
		return usage("title and markdown are required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO recipe(slug, title, meal_id, markdown, updated_at) VALUES (?,?,?,?,`+now+`)
		ON CONFLICT(slug) DO UPDATE SET title=excluded.title, meal_id=COALESCE(excluded.meal_id, meal_id),
		markdown=excluded.markdown, updated_at=excluded.updated_at`, slug, title, nullInt(mealID), markdown)
	return err
}

// GetRecipe returns one recipe with its markdown.
func (s *Store) GetRecipe(ctx context.Context, slug string) (*Recipe, error) {
	var r Recipe
	var meal sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT slug, title, meal_id, markdown, updated_at FROM recipe WHERE slug=?", slug).
		Scan(&r.Slug, &r.Title, &meal, &r.Markdown, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, usage("no recipe %q", slug)
	}
	if meal.Valid {
		r.MealID = &meal.Int64
	}
	return &r, err
}

// ListRecipes returns all recipes without their markdown, newest first.
func (s *Store) ListRecipes(ctx context.Context) ([]Recipe, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT slug, title, meal_id, updated_at FROM recipe ORDER BY updated_at DESC, slug")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Recipe{}
	for rows.Next() {
		var r Recipe
		var meal sql.NullInt64
		if err := rows.Scan(&r.Slug, &r.Title, &meal, &r.UpdatedAt); err != nil {
			return nil, err
		}
		if meal.Valid {
			r.MealID = &meal.Int64
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
