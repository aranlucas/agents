package grocerystore

import (
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/storage"
)

func TestRecordOrderCountsItemsAndRecentOrdersGroupProducts(t *testing.T) {
	requests := 0
	store := newFixtureStore(t, func(statements []storage.Statement) []storage.Result {
		requests++
		switch requests {
		case 1:
			return mutationResults(len(statements))
		case 2:
			// The eight results the profile snapshot query returns, in order:
			// preferred store, pantry, equipment, orders, order items, frequent
			// items, revision and artifact reference.
			return []storage.Result{
				queryResult(t), queryResult(t), queryResult(t),
				queryResult(
					t,
					Order{ID: "order_2", TotalItems: 1, PlacedAt: 2},
					Order{ID: "order_1", TotalItems: 3, PlacedAt: 1},
				),
				queryResult(
					t,
					map[string]any{"order_id": "order_2", "position": 0, "upc": "upc_3", "name": "Bread", "quantity": 1, "product_provider": "kroger", "product_id": "upc_3"},
					map[string]any{"order_id": "order_1", "position": 0, "upc": "upc_1", "name": "Milk", "quantity": 1, "product_provider": "kroger", "product_id": "upc_1"},
					map[string]any{"order_id": "order_1", "position": 1, "upc": "", "name": "Eggs", "quantity": 2, "product_provider": "trader_joes", "product_id": "sku_2"},
				),
				queryResult(t), queryResult(t), queryResult(t),
			}
		default:
			t.Fatalf("unexpected database request %d: %#v", requests, statements)
			return nil
		}
	})
	store.newID = func(string) (string, error) { return "order_1", nil }

	recorded, err := store.RecordOrder(t.Context(), "user_1", Order{Items: []OrderItem{
		{UPC: "upc_1", Name: "Milk", Quantity: 1},
		{Product: &ProductReference{Provider: "trader_joes", ID: "sku_2"}, Name: "Eggs", Quantity: 2},
	}}, time.UnixMilli(1_000))
	if err != nil {
		t.Fatal(err)
	}
	if recorded.ID != "order_1" || recorded.TotalItems != 3 || recorded.PlacedAt != 1 {
		t.Fatalf("recorded = %#v", recorded)
	}

	snapshot, err := store.loadShoppingProfileSnapshot(t.Context(), "user_1")
	if err != nil {
		t.Fatal(err)
	}
	orders := snapshot.Profile.RecentOrders
	if len(orders) != 2 || orders[0].ID != "order_2" || len(orders[1].Items) != 2 || orders[1].Items[1].Name != "Eggs" ||
		orders[1].Items[1].Product == nil || orders[1].Items[1].Product.Provider != "trader_joes" || orders[1].Items[1].UPC != "" {
		t.Fatalf("orders = %#v", orders)
	}
}

func TestResolveShopperFallsBackToKrogerNamespace(t *testing.T) {
	requests := 0
	store := newFixtureStore(t, func(statements []storage.Statement) []storage.Result {
		requests++
		if requests == 1 {
			return []storage.Result{queryResult(t)}
		}
		return []storage.Result{queryResult(t, map[string]string{"clerk_user_id": "user_1"})}
	})

	userID, err := store.ResolveShopper(t.Context(), "kroger_sub_1")
	if err != nil || userID != "kroger:kroger_sub_1" {
		t.Fatalf("fallback/error = %q / %v", userID, err)
	}
	userID, err = store.ResolveShopper(t.Context(), "kroger_sub_1")
	if err != nil || userID != "user_1" {
		t.Fatalf("linked/error = %q / %v", userID, err)
	}
}

func TestShoppingProfileDecodesEveryProfileSection(t *testing.T) {
	category := "appliance"
	store := newFixtureStore(t, func(statements []storage.Statement) []storage.Result {
		return []storage.Result{
			queryResult(t, PreferredStore{Provider: "kroger", LocationID: "loc_1", Name: "Kroger", SetAt: 1}),
			queryResult(t, PantryItem{Name: "Eggs", Quantity: 12, AddedAt: 1}),
			queryResult(t, EquipmentItem{Name: "Air fryer", Category: &category, AddedAt: 1}),
			queryResult(t), queryResult(t),
			queryResult(t, FrequentItem{Name: "Milk", UPC: "upc_1", Orders: 1, TotalQuantity: 1}),
			queryResult(t), queryResult(t),
		}
	})
	snapshot, err := store.loadShoppingProfileSnapshot(t.Context(), "user_1")
	if err != nil {
		t.Fatal(err)
	}
	profile := snapshot.Profile
	if profile.PreferredStore == nil || len(profile.Pantry) != 1 || len(profile.Equipment) != 1 || len(profile.FrequentItems) != 1 {
		t.Fatalf("shopping profile = %#v", profile)
	}
}

func mutationResults(count int) []storage.Result {
	results := make([]storage.Result, count)
	for index := range results {
		results[index] = mutationResult(1)
	}
	return results
}
