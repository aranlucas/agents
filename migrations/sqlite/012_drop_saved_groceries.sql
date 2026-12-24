-- 012_drop_saved_groceries.sql
-- Saved lists, recipes and households moved to the grocery MCP server and the
-- owner chose not to keep the old rows. Children go before the tables they
-- reference. Every migration runs at each start, so 004-008 recreate these
-- tables empty and this drops them again. Pantry, equipment, order, preferred
-- store and shopping_profile_* tables stay, as does the shared artifacts table.

DROP TABLE IF EXISTS grocery_list_item_product_refs;
DROP TABLE IF EXISTS grocery_list_item_upcs;
DROP TABLE IF EXISTS grocery_list_items;
DROP TABLE IF EXISTS grocery_lists;
DROP TABLE IF EXISTS recipe_ingredients;
DROP TABLE IF EXISTS recipe_steps;
DROP TABLE IF EXISTS recipe_tags;
DROP TABLE IF EXISTS recipes;
DROP TABLE IF EXISTS grocery_resource_artifacts;
DROP TABLE IF EXISTS household_invites;
DROP TABLE IF EXISTS household_members;
DROP TABLE IF EXISTS households;
