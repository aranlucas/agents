# Saved groceries

Saved lists, recipes, pantry, equipment, preferred store, recorded orders and households live in the grocery MCP server ([grocery-shopping-mcp](https://github.com/aranlucas/grocery-shopping-mcp), `KROGER_MCP_URL`). The grocery agent and the mobile app both use it, so each sees what the other saved. The gateway keeps only a conversation's working state: `shopping_list`, `product_matches`, `recipe` and the other drafts.

- The model gets the server's own tools, limited to the list in [kroger.go](../internal/agents/grocery/kroger.go). It cannot permanently delete a list or manage household members. Suggestions get only the tools that read.
- Without the shopper's token none of those tools exist, and the agent asks them to connect. Nothing is saved in the gateway instead.
- An edit that could replace someone's work must carry the version the agent read, for personal lists too. When an edit fails, the gateway rereads the record and returns it with the error.
- `shopping_profile` in the state is a copy of the account's profile, loaded before each run and after each change. The app's list screen uses its pantry. It is empty without a connection.

Nothing saved in the gateway before December 2026 was copied to the server. Migration `012` drops the old lists, recipes and households. The old pantry, equipment, order and preferred-store rows remain, but no agent reads them.
