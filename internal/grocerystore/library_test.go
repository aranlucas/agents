package grocerystore

import (
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/storage"
	"google.golang.org/adk/v2/artifact"
)

func TestSavedListPersistsItemsAndPublishesRevisions(t *testing.T) {
	store, _ := newLibraryEditStore(t)
	store.artifacts = newExplicitArtifactService()

	product := ProductReference{Provider: "trader_joes", ID: "sku_1700"}
	list, err := store.SaveList(t.Context(), "owner", SavedListInput{
		Title: "Weekend", Items: []NewItem{{Name: "Milk", Product: &product}, {Name: "Eggs", Quantity: "12"}},
	}, time.UnixMilli(1_000))
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := store.GetList(t.Context(), "owner", list.ID)
	if err != nil || persisted.ArtifactVersion != 1 || len(persisted.Items) != 2 || persisted.Items[1].Quantity != "12" ||
		persisted.Items[0].Product == nil || *persisted.Items[0].Product != product || persisted.Items[0].Upc != nil {
		t.Fatalf("persisted list = %#v, error = %v", persisted, err)
	}
	title := "Updated list"
	updated, err := store.UpdateList(t.Context(), "owner", list.ID, ListPatch{Title: &title}, time.UnixMilli(2_000))
	if err != nil || updated.ArtifactVersion != 2 {
		t.Fatalf("updated list = %#v, error = %v", updated, err)
	}

	loaded, err := store.artifacts.Load(t.Context(), &artifact.LoadRequest{
		AppName: groceryLibraryApp, UserID: "owner", SessionID: list.ID, FileName: listArtifactName,
	})
	if err != nil || loaded.Part == nil || loaded.Part.InlineData == nil || !strings.Contains(string(loaded.Part.InlineData.Data), `"title":"Updated list"`) {
		t.Fatalf("artifact = %#v, err = %v", loaded, err)
	}
}

func TestSaveRecipeNormalizesTagsAndAssignsArtifactVersion(t *testing.T) {
	store := newFixtureStore(t, func(statements []storage.Statement) []storage.Result {
		results := make([]storage.Result, len(statements))
		for index := range results {
			results[index] = mutationResult(1)
		}
		return results
	})
	store.artifacts = newExplicitArtifactService()
	ids := []string{"recipe_1", "ingredient_1", "step_1"}
	store.newID = func(string) (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}

	recipe, err := store.SaveRecipe(t.Context(), "user_1", SavedRecipeInput{
		Title: "Pasta", Description: "Fast dinner", Servings: "4",
		Ingredients: []NewIngredient{{Name: "Pasta", Quantity: "1", Unit: "lb"}},
		Steps:       []string{"Boil the pasta"}, Tags: []string{"Dinner", "Quick", "quick"},
	}, time.UnixMilli(2_000))
	if err != nil {
		t.Fatal(err)
	}
	if recipe.ArtifactVersion != 1 || len(recipe.Ingredients) != 1 || len(recipe.Steps) != 1 || len(recipe.Tags) != 2 {
		t.Fatalf("recipe = %#v", recipe)
	}
}
