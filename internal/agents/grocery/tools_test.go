package grocery

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestGroceryCartUpdateRequiresConnectedState(t *testing.T) {
	state := newGroceryState(false)
	_, err := updateCart(&state, CartArgs{Items: []CartItem{{Name: "Milk", Quantity: 1, Price: 4.29, UPC: "00011110042908"}}})
	if !errors.Is(err, ErrKrogerDisconnected) {
		t.Fatalf("error = %v", err)
	}
	if len(state.Cart) != 0 {
		t.Fatal("disconnected cart update mutated state")
	}
}

func TestGroceryShoppingListAndLiveCartRemainDistinct(t *testing.T) {
	state := newGroceryState(true)
	state.ShoppingList = []string{"2x milk", "eggs"}
	cart, err := updateCart(&state, CartArgs{Items: []CartItem{{Name: "Milk", Quantity: 2, Price: 4.29, UPC: "00011110042908"}}})
	if err != nil || !cart.OK || len(state.ShoppingList) != 2 || len(state.Cart) != 1 || state.Cart[0].UPC != "00011110042908" {
		t.Fatalf("cart/state/error = %#v / %#v / %v", cart, state, err)
	}
}

func TestGroceryProductMatchesPreserveKrogerImages(t *testing.T) {
	state := newGroceryState(true)
	result, err := setProductMatches(&state, ProductMatchesArgs{Items: []ProductMatch{{
		Query: "milk", Name: "Kroger Whole Milk", UPC: "0001111041700",
		ImageURL: "https://www.kroger.com/product/images/thumbnail/front/0001111041700",
		Price:    3.99, Size: "1 gal",
	}}})
	if err != nil || !result.OK || len(state.ProductMatches) != 1 || state.ProductMatches[0].ImageURL == "" {
		t.Fatalf("result/state/error = %#v / %#v / %v", result, state, err)
	}
}

func TestGroceryProductMatchesRejectNonKrogerImagesTransactionally(t *testing.T) {
	state := newGroceryState(true)
	state.ProductMatches = []ProductMatch{{Query: "eggs", Name: "Eggs", UPC: "0001111000011"}}
	result, err := setProductMatches(&state, ProductMatchesArgs{Items: []ProductMatch{{
		Query: "milk", Name: "Milk", UPC: "0001111041700", ImageURL: "https://example.com/milk.jpg",
	}}})
	if err != nil || result.OK || result.Error == nil || len(state.ProductMatches) != 1 || state.ProductMatches[0].Query != "eggs" {
		t.Fatalf("result/state/error = %#v / %#v / %v", result, state, err)
	}
}

func TestGroceryRejectsInvalidCartDataTransactionally(t *testing.T) {
	state := newGroceryState(true)
	badCart, _ := updateCart(&state, CartArgs{Items: []CartItem{{Name: "Milk", Quantity: 0, Price: 1, UPC: "not-a-upc"}}})
	if badCart.OK || badCart.Error == nil || len(state.Cart) != 0 {
		t.Fatalf("result/state = %#v / %#v", badCart, state)
	}
}

func TestGroceryMealPlanIsStreamedStateTarget(t *testing.T) {
	state := newGroceryState(true)
	result, _ := setMealPlan(&state, MealPlanArgs{Plan: "## Day 1: Strength\n- Dinner: salmon bowl"})
	if !result.OK || state.MealPlan == "" || state.Status != StatusPlanning {
		t.Fatalf("result/state = %#v / %#v", result, state)
	}
}

func newGroceryState(connected bool) GroceryState {
	state := Defaults()
	state.KrogerConnected = connected
	return state
}

func TestReadStateNormalizesNullShoppingCollections(t *testing.T) {
	state := readState(groceryState{
		"shopping_list": nil,
		"shopping_profile": map[string]any{
			"pantry": nil, "equipment": nil, "frequent_items": nil,
			"recent_orders": []any{map[string]any{"id": "order", "items": nil}},
		},
	})
	profile := state.ShoppingProfile
	if state.ShoppingList == nil || profile.Pantry == nil || profile.Equipment == nil || profile.FrequentItems == nil || len(profile.RecentOrders) != 1 || profile.RecentOrders[0].Items == nil {
		t.Fatalf("null collections were not normalized: %#v", state)
	}
}

func TestChangingAReadyShoppingListMakesItADraftAgain(t *testing.T) {
	ready := map[string]any{"shopping_list": []string{"milk"}, "status": "ready"}
	for name, items := range map[string]any{"replaced": []any{" eggs "}, "emptied": []any{}, "null": nil} {
		t.Run(name, func(t *testing.T) {
			result := turn{server: newGroceryServer(t), state: ready, calls: toolCall("set_shopping_list", map[string]any{"title": "Weekly", "items": items})}.run(t)
			if result.state.Status != StatusPlanning || slices.Contains(result.state.ShoppingList, "milk") || slices.Contains(result.state.ShoppingList, " eggs ") || result.stored["shopping_list"] == nil {
				t.Fatalf("status/list = %q / %#v, response = %v", result.state.Status, result.stored["shopping_list"], result.responses)
			}
		})
	}
}

func TestSetShoppingListRejectsBlankItemsTransactionally(t *testing.T) {
	result := turn{server: newGroceryServer(t), state: map[string]any{"shopping_list": []string{"milk"}, "status": "ready"}, calls: toolCall("set_shopping_list", map[string]any{"items": []any{"eggs", " "}})}.run(t)
	if !slices.Equal(result.state.ShoppingList, []string{"milk"}) || result.state.Status != StatusReady {
		t.Fatalf("status/list = %q / %q, response = %v", result.state.Status, result.state.ShoppingList, result.responses)
	}
}

func TestSetRecipeWritesCompleteStructuredDraft(t *testing.T) {
	result := turn{server: newGroceryServer(t), connected: true, calls: toolCall("set_recipe", map[string]any{
		"title": "Pasta", "ingredients": []any{map[string]any{"name": "Pasta", "quantity": "1", "unit": "lb", "note": ""}}, "steps": []any{" Boil pasta "},
	})}.run(t)
	recipe := result.state.Recipe
	if recipe == nil || recipe.Title != "Pasta" || len(recipe.Ingredients) != 1 || len(recipe.Steps) != 1 || recipe.Steps[0] != "Boil pasta" {
		t.Fatalf("recipe = %#v, response = %v", recipe, result.responses)
	}
}

func TestShoppingListTitleLimitCountsCharactersNotBytes(t *testing.T) {
	for name, test := range map[string]struct {
		title string
		ok    bool
	}{
		"70 Cyrillic characters":  {strings.Repeat("с", 70), true},
		"120 Cyrillic characters": {strings.Repeat("с", 120), true},
		"121 Cyrillic characters": {strings.Repeat("с", 121), false},
		"121 ASCII characters":    {strings.Repeat("a", 121), false},
	} {
		t.Run(name, func(t *testing.T) {
			var state GroceryState
			result, err := setShoppingList(&state, ShoppingListArgs{Title: test.title, Items: []string{"milk"}})
			if err != nil || result.OK != test.ok {
				t.Fatalf("result = %#v, err = %v, want ok=%v", result, err, test.ok)
			}
			if test.ok != (state.ListTitle == test.title) {
				t.Fatalf("saved title = %q", state.ListTitle)
			}
		})
	}
}
