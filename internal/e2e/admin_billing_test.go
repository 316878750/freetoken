package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestAdminBilling covers C3: model groups, special discounts, admin user
// management, wallet recharge/adjust, guards and audit entries.
func TestAdminBilling(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- register admin (root) + two ordinary users ------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "root@example.com", "password": "root-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register root: %d %s", status, body)
	}
	root, err := e.st.GetUserByEmail(ctx, "root@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, root.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	bobP := &env{t: t, client: newClient(newJar(t))}
	status, body = bobP.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "bob@example.com", "password": "bob-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register bob: %d %s", status, body)
	}
	bob, err := e.st.GetUserByEmail(ctx, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// --- non-admin cannot access admin billing endpoints ---------------------------
	status, _ = bobP.do(http.MethodGet, e.console.URL+"/api/admin/model-groups", nil, nil)
	if status != http.StatusForbidden {
		t.Fatalf("bob groups: expected 403, got %d", status)
	}
	status, _ = bobP.do(http.MethodGet, e.console.URL+"/api/admin/users", nil, nil)
	if status != http.StatusForbidden {
		t.Fatalf("bob users: expected 403, got %d", status)
	}

	// --- groups CRUD -----------------------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/model-groups", map[string]any{
		"name": "flagship", "description": "large models", "discount_bps": 8000, "sort_order": 1,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create group: %d %s", status, body)
	}
	groupID := int64(decodeMap(t, body)["group"].(map[string]any)["id"].(float64))

	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/model-groups", map[string]any{
		"name": "flagship", "discount_bps": 9000,
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("duplicate group: expected 409, got %d %s", status, body)
	}
	for _, bad := range []map[string]any{
		{"name": "", "discount_bps": 8000},
		{"name": "ok", "discount_bps": 0},
		{"name": "ok", "discount_bps": 10001},
	} {
		status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/model-groups", bad, csrfHeader)
		if status != http.StatusBadRequest {
			t.Fatalf("bad group %v: expected 400, got %d", bad, status)
		}
	}

	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/model-groups", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"name":"flagship"`) {
		t.Fatalf("list groups: %d %s", status, body)
	}
	// PATCH discount + enabled.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/model-groups/"+itoa64(groupID), map[string]any{
		"discount_bps": 7500, "description": "updated",
	}, csrfHeader)
	if status != http.StatusOK || !strings.Contains(string(body), `"discount_bps":7500`) {
		t.Fatalf("patch group: %d %s", status, body)
	}
	// Patch back to 8000 so later price assertions are simple.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/model-groups/"+itoa64(groupID), map[string]any{"discount_bps": 8000}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch group back: %d %s", status, body)
	}

	// Assign a real seeded model to the group and price it.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models?query=llama-3.3-70b-versatile", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("list models: %d %s", status, body)
	}
	var modelID int64
	var modelFound bool
	for _, raw := range decodeMap(t, body)["models"].([]any) {
		m := raw.(map[string]any)
		if m["provider_id"] == "groq" && m["model_id"] == "llama-3.3-70b-versatile" {
			modelID = int64(m["id"].(float64))
			modelFound = true
		}
	}
	if !modelFound {
		t.Fatal("groq llama-3.3-70b-versatile not found")
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa64(modelID), map[string]any{
		"group_id": groupID, "price_input_micro": 2_000_000, "price_output_micro": 4_000_000,
		"price_cache_read_micro": 500_000, "price_cache_write_micro": 2_500_000,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch model pricing: %d %s", status, body)
	}
	mm := decodeMap(t, body)["model"].(map[string]any)
	if int64(mm["price_input_micro"].(float64)) != 2_000_000 || int64(mm["group_id"].(float64)) != groupID {
		t.Fatalf("model pricing not persisted: %v", mm)
	}
	if int64(mm["price_cache_read_micro"].(float64)) != 500_000 || int64(mm["price_cache_write_micro"].(float64)) != 2_500_000 {
		t.Fatalf("cache pricing not persisted: %v", mm)
	}
	// Bad price / discount are rejected.
	for _, bad := range []map[string]any{
		{"price_input_micro": -1},
		{"price_cache_read_micro": -1},
		{"price_cache_write_micro": 100_000_000_000 + 1},
		{"discount_bps": 0},
		{"group_id": 999999},
	} {
		status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa64(modelID), bad, csrfHeader)
		if status != http.StatusBadRequest {
			t.Fatalf("bad model patch %v: expected 400, got %d", bad, status)
		}
	}
	// Filter models by group.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models?group_id="+itoa64(groupID), nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), "llama-3.3-70b-versatile") {
		t.Fatalf("filter by group: %d %s", status, body)
	}
	// Unknown group filter returns nothing.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models?group_id=none", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), "llama-3.3-70b-versatile") {
		t.Fatalf("ungrouped filter: %d %s", status, body)
	}

	// --- special discounts -------------------------------------------------------------
	// Base price with group discount: pricing = 8000bps.
	pricing, err := e.st.ResolvePricing(ctx, bob.ID, modelID)
	if err != nil || pricing.DiscountBps != 8000 || pricing.DiscountSource != "group" {
		t.Fatalf("pricing before special = %+v err=%v", pricing, err)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": bob.ID, "catalog_model_id": modelID, "discount_bps": 6000, "note": "vip deal",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("upsert discount: %d %s", status, body)
	}
	pricing, _ = e.st.ResolvePricing(ctx, bob.ID, modelID)
	if pricing.DiscountBps != 6000 || pricing.DiscountSource != "special" {
		t.Fatalf("special discount not effective: %+v", pricing)
	}
	// Bad inputs.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": bob.ID, "catalog_model_id": modelID, "discount_bps": 0,
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("bad discount bps: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": 999999, "catalog_model_id": modelID, "discount_bps": 5000,
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown user discount: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": bob.ID, "catalog_model_id": modelID, "discount_bps": 5000, "expires_at": "not-a-date",
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("bad expires_at: expected 400, got %d", status)
	}

	// List discounts with joined user email and model ID.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/discounts", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"user_email":"bob@example.com"`) || !strings.Contains(string(body), `"model_id":"llama-3.3-70b-versatile"`) {
		t.Fatalf("list discounts: %d %s", status, body)
	}

	// Expired discount is ignored by pricing resolution.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": bob.ID, "catalog_model_id": modelID, "discount_bps": 4000, "expires_at": "2020-01-01T00:00:00Z",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("expired discount upsert: %d %s", status, body)
	}
	pricing, _ = e.st.ResolvePricing(ctx, bob.ID, modelID)
	if pricing.DiscountBps != 8000 || pricing.DiscountSource != "group" {
		t.Fatalf("expired special discount should fall back to group: %+v", pricing)
	}
	// Set it back to a live 6000 and then delete.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/discounts", map[string]any{
		"user_id": bob.ID, "catalog_model_id": modelID, "discount_bps": 6000,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("restore discount: %d", status)
	}
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/discounts/"+itoa64(bob.ID)+"/"+itoa64(modelID), nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("delete discount: expected 204, got %d", status)
	}
	pricing, _ = e.st.ResolvePricing(ctx, bob.ID, modelID)
	if pricing.DiscountBps != 8000 {
		t.Fatalf("after delete pricing = %+v", pricing)
	}
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/discounts/"+itoa64(bob.ID)+"/"+itoa64(modelID), nil, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("delete missing discount: expected 404, got %d", status)
	}

	// --- users: list, filters, detail ---------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/users?query=bob", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("list users: %d %s", status, body)
	}
	users := decodeMap(t, body)["users"].([]any)
	if len(users) != 1 || users[0].(map[string]any)["email"] != "bob@example.com" {
		t.Fatalf("users filter: %v", users)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/users?status=bogus", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad status filter: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/users?plan=bogus", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad plan filter: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/users/notanumber", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad user id: expected 400, got %d", status)
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("get user: %d %s", status, body)
	}
	detail := decodeMap(t, body)
	if _, ok := detail["wallet"]; !ok {
		t.Fatalf("user detail missing wallet: %s", body)
	}
	if _, ok := detail["ledger"]; !ok {
		t.Fatalf("user detail missing ledger: %s", body)
	}

	// --- wallet recharge/adjust ---------------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/users/"+itoa64(bob.ID)+"/wallet", map[string]any{
		"kind": "recharge", "amount_micro": 5_000_000, "note": "manual top-up",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("recharge: %d %s", status, body)
	}
	wm := decodeMap(t, body)["wallet"].(map[string]any)
	if int64(wm["balance_micro"].(float64)) != 5_000_000 || int64(wm["total_recharged_micro"].(float64)) != 5_000_000 {
		t.Fatalf("wallet after recharge = %v", wm)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/users/"+itoa64(bob.ID)+"/wallet", map[string]any{
		"kind": "adjust", "amount_micro": -1_000_000, "note": "correction",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("adjust: %d %s", status, body)
	}
	wm = decodeMap(t, body)["wallet"].(map[string]any)
	if int64(wm["balance_micro"].(float64)) != 4_000_000 || int64(wm["total_recharged_micro"].(float64)) != 5_000_000 {
		t.Fatalf("wallet after adjust = %v", wm)
	}
	// Over-adjust is rejected (balance would go negative).
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/users/"+itoa64(bob.ID)+"/wallet", map[string]any{
		"kind": "adjust", "amount_micro": -9_000_000, "note": "too much",
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("over-adjust: expected 409, got %d %s", status, body)
	}
	// Validation failures.
	for _, bad := range []map[string]any{
		{"kind": "recharge", "amount_micro": 0},
		{"kind": "recharge", "amount_micro": -5},
		{"kind": "recharge", "amount_micro": 2_000_000_000_000},
		{"kind": "adjust", "amount_micro": 0},
		{"kind": "gift", "amount_micro": 100},
	} {
		status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/users/"+itoa64(bob.ID)+"/wallet", bad, csrfHeader)
		if status != http.StatusBadRequest {
			t.Fatalf("bad wallet op %v: expected 400, got %d", bad, status)
		}
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/users/999999/wallet", map[string]any{
		"kind": "recharge", "amount_micro": 100,
	}, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("wallet on unknown user: expected 404, got %d", status)
	}
	// Bob's ledger now has recharge + adjust entries.
	status, body = bobP.do(http.MethodGet, e.console.URL+"/api/wallet", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("bob wallet: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"kind":"recharge"`) || !strings.Contains(string(body), `"kind":"adjust"`) {
		t.Fatalf("bob ledger missing recharge/adjust: %s", body)
	}

	// --- user updates + guards ----------------------------------------------------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"plan": "plus"}, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["user"].(map[string]any)["plan"] != "plus" {
		t.Fatalf("set plan: %d %s", status, body)
	}
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"plan": "gold"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("bad plan: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"role": "superuser"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("bad role: expected 400, got %d", status)
	}
	// Suspending bob takes effect immediately on the public API (its token is rejected).
	status, body = bobP.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "bob"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("bob token: %d %s", status, body)
	}
	bobToken := decodeMap(t, body)["token"].(string)
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"status": "suspended"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("suspend bob: %d", status)
	}
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer " + bobToken})
	if status != http.StatusUnauthorized {
		t.Fatalf("suspended user token: expected 401, got %d", status)
	}
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"status": "active"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("reactivate bob: %d", status)
	}
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer " + bobToken})
	if status != http.StatusOK {
		t.Fatalf("reactivated user token: expected 200, got %d", status)
	}

	// Self guards: root cannot ban or demote itself.
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(root.ID), map[string]any{"status": "suspended"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("self suspend: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(root.ID), map[string]any{"role": "user"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("self demote: expected 400, got %d", status)
	}

	// Last-admin guard: promote bob to admin from root, then root demotes bob (ok:
	// two admins), then bob tries to demote root but root is the last admin? No —
	// bob is still admin. Demote bob first, then verify root cannot be demoted by
	// anyone else because the count would drop below one (covered by self guard).
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"role": "admin"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("promote bob: %d", status)
	}
	// Bob (now admin) suspends root — allowed since two admins exist.
	status, body = bobP.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(root.ID), map[string]any{"status": "suspended"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("bob suspends root: %d %s", status, body)
	}
	// Now bob is the only active admin: bob cannot demote himself (self guard),
	// and nobody can suspend the last admin via another admin (root can't act).
	status, _ = bobP.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(bob.ID), map[string]any{"status": "suspended"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("last admin self suspend: expected 400, got %d", status)
	}
	// Restore: bob reactivates root, then root demotes bob.
	status, _ = bobP.do(http.MethodPatch, e.console.URL+"/api/admin/users/"+itoa64(root.ID), map[string]any{"status": "active"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("bob reactivates root: %d", status)
	}

	// --- audit trail ---------------------------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/audit?limit=200", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("audit: %d %s", status, body)
	}
	for _, want := range []string{"admin.group.create", "admin.group.update", "admin.discount.set", "admin.discount.delete", "admin.user.update", "admin.user.recharge", "admin.user.adjust"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("audit missing %s: %s", want, body)
		}
	}

	// --- deleting a group clears models' group_id but keeps the model --------------------
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/model-groups/"+itoa64(groupID), nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("delete group: expected 204, got %d", status)
	}
	m, err := e.st.GetModelByID(ctx, modelID)
	if err != nil || m.GroupID != nil {
		t.Fatalf("model group not cleared: %+v err=%v", m, err)
	}
	pricing, _ = e.st.ResolvePricing(ctx, bob.ID, modelID)
	if pricing.DiscountBps != 10000 {
		t.Fatalf("pricing after group delete = %+v", pricing)
	}

	// --- overview stats reflects the new counters ------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("overview: %d %s", status, body)
	}
	var ov map[string]any
	if err := json.Unmarshal(body, &ov); err != nil {
		t.Fatal(err)
	}
	if _, ok := ov["stats"]; !ok {
		t.Fatalf("overview missing stats: %s", body)
	}
}
