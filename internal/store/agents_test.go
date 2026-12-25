package store_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

func TestAgentStoreLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Agents()
	a := &store.Agent{
		ID:          "agt_1",
		UserID:      "bot_1",
		Username:    "agent-helper",
		DisplayName: "Helper Bot",
		OwnerUserID: "usr_alice",
		TokenHash:   "hash1",
		TokenState:  store.AgentTokenActive,
		CreatedBy:   "admin",
	}
	if err := st.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetAgent(ctx, "agt_1")
	if err != nil || got.Username != a.Username || got.UserID != "bot_1" || got.TokenHash != "hash1" || got.OwnerUserID != "usr_alice" || got.CreatedAt.IsZero() {
		t.Fatalf("GetAgent: %+v %v", got, err)
	}
	byHash, err := st.GetAgentByTokenHash(ctx, "hash1")
	if err != nil || byHash.ID != "agt_1" {
		t.Fatalf("GetAgentByTokenHash: %+v %v", byHash, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	if err := st.TouchAgentLastUsed(ctx, "agt_1", now); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetAgent(ctx, "agt_1")
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(now) {
		t.Fatalf("LastUsedAt = %v, want %v", got.LastUsedAt, now)
	}

	for _, dup := range []store.Agent{
		{ID: "agt_2", UserID: "bot_2", Username: "agent-helper"},
		{ID: "agt_2", UserID: "bot_1", Username: "agent-other"},
	} {
		dup.OwnerUserID, dup.TokenHash, dup.TokenState, dup.CreatedBy = "usr_bob", "hash2", store.AgentTokenActive, "admin"
		if err := st.CreateAgent(ctx, &dup); !errors.Is(err, store.ErrAlreadyExists) {
			t.Fatalf("duplicate %+v: %v", dup, err)
		}
	}

	if err := st.SetAgentToken(ctx, "agt_1", store.AgentTokenExpect{TokenHash: "hash1", State: store.AgentTokenActive, Revision: 0}, "", store.AgentTokenExpired, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetAgentByTokenHash(ctx, "hash1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired token still resolved: %v", err)
	}
	if got, _ := st.GetAgent(ctx, "agt_1"); got.TokenHash != "" || got.TokenState != store.AgentTokenExpired || got.TokenRevision != 1 {
		t.Fatalf("after expiry: %+v", got)
	}
	if err := st.SetAgentToken(ctx, "agt_1", store.AgentTokenExpect{TokenHash: "", State: store.AgentTokenExpired, Revision: 1}, "hash3", store.AgentTokenActive, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatal(err)
	}
	// A writer that read an older token snapshot loses: the newer one stays recorded.
	if err := st.SetAgentToken(ctx, "agt_1", store.AgentTokenExpect{TokenHash: "", State: store.AgentTokenExpired, Revision: 1}, "hash4", store.AgentTokenActive, nil, false, store.AgentIssuer{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetAgentToken from a stale token snapshot: %v", err)
	}
	if err := st.SetAgentToken(ctx, "missing", store.AgentTokenExpect{State: store.AgentTokenActive}, "", store.AgentTokenRevoked, nil, false, store.AgentIssuer{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SetAgentToken missing: %v", err)
	}

	byOwner, err := st.ListAgentsByOwner(ctx, "usr_alice")
	if err != nil || len(byOwner) != 1 || byOwner[0].ID != "agt_1" {
		t.Fatalf("ListAgentsByOwner: %+v %v", byOwner, err)
	}
	list, err := st.ListAgents(ctx)
	if err != nil || len(list) != 1 || list[0].TokenHash != "hash3" {
		t.Fatalf("ListAgents: %+v %v", list, err)
	}
	if err := st.DeleteAgent(ctx, "agt_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetAgent(ctx, "agt_1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetAgent after delete: %v", err)
	}
	if err := st.DeleteAgent(ctx, "agt_1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeleteAgent twice: %v", err)
	}
}

// An active token needs its hash; an ended one must not keep one.
func TestAgentTokenStateIsConsistent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Agents()
	bad := []struct{ hash, state string }{
		{"", store.AgentTokenActive},
		{"hash1", store.AgentTokenRevoked},
		{"hash1", store.AgentTokenExpired},
		{"hash1", "bogus"},
	}
	for _, b := range bad {
		a := &store.Agent{ID: "agt", UserID: "bot_x", Username: "agent-x", OwnerUserID: "usr_a", TokenHash: b.hash, TokenState: b.state, CreatedBy: "admin"}
		if err := st.CreateAgent(ctx, a); err == nil {
			t.Fatalf("CreateAgent accepted %+v", b)
		}
	}
	a := &store.Agent{ID: "agt", UserID: "bot_x", Username: "agent-x", OwnerUserID: "usr_a", TokenHash: "hash1", TokenState: store.AgentTokenActive, CreatedBy: "admin"}
	if err := st.CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		if err := st.SetAgentToken(ctx, "agt", store.AgentTokenExpect{TokenHash: "hash1", State: store.AgentTokenActive, Revision: 0}, b.hash, b.state, nil, false, store.AgentIssuer{}); err == nil {
			t.Fatalf("SetAgentToken accepted %+v", b)
		}
	}
}

// A prior directory offboarding can remove the human row before staff remove their bot.
// The retained subject mapping is exact provenance; names and audit text are not used.
func TestRemovedAgentRetainsOffboardedOwnerForErasure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const org = "00000000-0000-4000-8000-0000000000d8"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	owner := &store.User{ID: "history-owner", Username: "history-owner", OrgID: org, SSOProvider: "kyidentity", SSOSubject: "history-sub", Role: "user", Status: "active"}
	bot := &store.User{ID: "history-bot", Username: "agent-history", SSOProvider: "bot", Role: "bot", Status: "active"} // legacy org-less bot
	unrelated := &store.User{ID: "unrelated-bot", Username: "agent-history-other", SSOProvider: "bot", Role: "bot", Status: "active"}
	for _, u := range []*store.User{owner, bot, unrelated} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	a := &store.Agent{ID: "history-agent", UserID: bot.ID, Username: bot.Username, OwnerUserID: owner.ID, TokenHash: "history-hash", TokenState: store.AgentTokenActive, CreatedBy: "admin"}
	if err := st.Agents().CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if applied, err := st.Users().DeleteDirectoryUser(ctx, owner, "https://id.example", store.DirectoryEvent{ID: "history-offboard", Revision: 1}); err != nil || !applied {
		t.Fatalf("offboard: %v %v", applied, err)
	}
	if err := st.Agents().DeleteAgent(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().EraseUser(ctx, org, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().GetUserByID(ctx, bot.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("historical bot account survived: %v", err)
	}
	if _, err := st.Users().GetUserByID(ctx, unrelated.ID); err != nil {
		t.Fatalf("unrelated bot was guessed from its name: %v", err)
	}
}

// TestAgentTokenRevokeBeatsStaleReissue verifies both race orderings between a bot token
// reissue and a concurrent revoke (including the ABA case where inactive states share an empty
// token_hash) on both SQLite and PostgreSQL.
func TestAgentTokenRevokeBeatsStaleReissue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t).Agents()
	expectOf := func(a *store.Agent) store.AgentTokenExpect {
		return store.AgentTokenExpect{TokenHash: a.TokenHash, State: a.TokenState, Revision: a.TokenRevision}
	}

	// Ordering 1a: expired -> concurrent revoke commits first -> stale reissue must fail.
	a1 := &store.Agent{
		ID: "agt_race_1a", UserID: "bot_race_1a", Username: "agent-race-1a",
		DisplayName: "Race 1a", OwnerUserID: "usr_race", TokenHash: "",
		TokenState: store.AgentTokenExpired, CreatedBy: "admin",
	}
	if err := st.CreateAgent(ctx, a1); err != nil {
		t.Fatal(err)
	}
	snap1a, err := st.GetAgent(ctx, a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentToken(ctx, a1.ID, expectOf(snap1a), "", store.AgentTokenRevoked, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatalf("ordering 1a concurrent revoke: %v", err)
	}
	if err := st.SetAgentToken(ctx, a1.ID, expectOf(snap1a), "hash_revived_1a", store.AgentTokenActive, nil, false, store.AgentIssuer{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ordering 1a stale reissue after revoke = %v, want ErrNotFound", err)
	}
	if got, err := st.GetAgent(ctx, a1.ID); err != nil || got.TokenState != store.AgentTokenRevoked || got.TokenHash != "" || got.TokenRevision != 1 {
		t.Fatalf("ordering 1a final state = %+v err=%v", got, err)
	}

	// Ordering 1b (ABA): revoked(rev=0) -> reissue(rev=1) -> revoke(rev=2) -> stale reissue(rev=0) must fail.
	a1b := &store.Agent{
		ID: "agt_race_1b", UserID: "bot_race_1b", Username: "agent-race-1b",
		DisplayName: "Race 1b", OwnerUserID: "usr_race", TokenHash: "",
		TokenState: store.AgentTokenRevoked, CreatedBy: "admin",
	}
	if err := st.CreateAgent(ctx, a1b); err != nil {
		t.Fatal(err)
	}
	staleABA, err := st.GetAgent(ctx, a1b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentToken(ctx, a1b.ID, expectOf(staleABA), "hash_mid_1b", store.AgentTokenActive, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatalf("ordering 1b intervening reissue: %v", err)
	}
	mid, err := st.GetAgent(ctx, a1b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentToken(ctx, a1b.ID, expectOf(mid), "", store.AgentTokenRevoked, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatalf("ordering 1b intervening revoke: %v", err)
	}
	if err := st.SetAgentToken(ctx, a1b.ID, expectOf(staleABA), "hash_aba_revived", store.AgentTokenActive, nil, false, store.AgentIssuer{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ordering 1b ABA stale reissue = %v, want ErrNotFound", err)
	}
	if got, err := st.GetAgent(ctx, a1b.ID); err != nil || got.TokenState != store.AgentTokenRevoked || got.TokenHash != "" || got.TokenRevision != 2 {
		t.Fatalf("ordering 1b final state = %+v err=%v", got, err)
	}

	// Ordering 2: reissue commits first -> concurrent revoke retries on ErrNotFound and wins.
	a2 := &store.Agent{
		ID: "agt_race_2", UserID: "bot_race_2", Username: "agent-race-2",
		DisplayName: "Race 2", OwnerUserID: "usr_race", TokenHash: "",
		TokenState: store.AgentTokenExpired, CreatedBy: "admin",
	}
	if err := st.CreateAgent(ctx, a2); err != nil {
		t.Fatal(err)
	}
	snap2, err := st.GetAgent(ctx, a2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentToken(ctx, a2.ID, expectOf(snap2), "hash_reissued_2", store.AgentTokenActive, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatalf("ordering 2 reissue: %v", err)
	}
	// Revoke first attempts with stale snapshot (gets ErrNotFound), reloads, and commits revoke.
	if err := st.SetAgentToken(ctx, a2.ID, expectOf(snap2), "", store.AgentTokenRevoked, nil, false, store.AgentIssuer{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ordering 2 stale revoke = %v, want ErrNotFound", err)
	}
	fresh2, err := st.GetAgent(ctx, a2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentToken(ctx, a2.ID, expectOf(fresh2), "", store.AgentTokenRevoked, nil, false, store.AgentIssuer{}); err != nil {
		t.Fatalf("ordering 2 retried revoke: %v", err)
	}
	if got, err := st.GetAgent(ctx, a2.ID); err != nil || got.TokenState != store.AgentTokenRevoked || got.TokenHash != "" || got.TokenRevision != 2 {
		t.Fatalf("ordering 2 final state = %+v err=%v", got, err)
	}
	if _, err := st.GetAgentByTokenHash(ctx, "hash_reissued_2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ordering 2 reissued token still active: %v", err)
	}
}

// TestAgentRenewalRejectsConcurrentVouch verifies that SetAgentToken with invalidateDevices=true
// atomically advances e2ee_bot_devices.epoch (both from an existing epoch E and from unvouched
// epoch 0) so a concurrent pre-renewal PutBotDevices compare-and-swap fails with ErrE2EEVersion.
func TestAgentRenewalRejectsConcurrentVouch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const org = "00000000-0000-4000-8000-0000000000e1"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	owner := &store.User{
		ID: "usr_ren_cv", Username: "rencvowner", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-ren-cv", OrgID: org,
	}
	botA := &store.User{ID: "bot_ren_cv_a", Username: "agent-ren-cv-a", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: org}
	botB := &store.User{ID: "bot_ren_cv_b", Username: "agent-ren-cv-b", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: org}
	for _, u := range []*store.User{owner, botA, botB} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.E2EE().PutMasterKey(ctx, &store.E2EEMasterKey{
		TenantID: org, UserID: owner.ID, Version: 1, MasterKey: "mk", SelfSignature: "ms",
		BackupKey: "bk", BackupSignature: "bs", RecoveryMaster: "rm", RecoveryBackup: "rb",
	}, 0); err != nil {
		t.Fatalf("PutMasterKey: %v", err)
	}
	okProof := func(string) error { return nil }

	// Case A: existing vouched list at epoch 1 -> renewal advances to epoch 2 -> stale (1->2) fails.
	a := &store.Agent{
		ID: "agt_ren_cv_a", UserID: botA.ID, Username: botA.Username, DisplayName: "Bot A",
		OwnerUserID: owner.ID, TokenHash: "hash_a1", TokenState: store.AgentTokenActive, CreatedBy: "admin",
	}
	if err := st.Agents().CreateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botA.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: 1, Devices: `[{"device_id":"DEV1"}]`, Signature: "sig1",
	}, 0, okProof); err != nil {
		t.Fatalf("PutBotDevices initial: %v", err)
	}
	if err := st.Agents().SetAgentToken(ctx, a.ID, store.AgentTokenExpect{
		TokenHash: "hash_a1", State: store.AgentTokenActive, Revision: 0,
	}, "hash_a2", store.AgentTokenActive, nil, true, store.AgentIssuer{}); err != nil {
		t.Fatalf("SetAgentToken renew A: %v", err)
	}
	// Pre-renewal write expecting epoch 1 must fail with ErrE2EEVersion.
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botA.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: 2, Devices: `[{"device_id":"DEV1"}]`, Signature: "sig_stale",
	}, 1, okProof); !errors.Is(err, store.ErrE2EEVersion) {
		t.Fatalf("stale PutBotDevices(1->2) after renewal = %v, want ErrE2EEVersion", err)
	}
	// Post-renewal write expecting bumped epoch 2 succeeds.
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botA.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: 3, Devices: `[{"device_id":"DEV1"}]`, Signature: "sig_fresh",
	}, 2, okProof); err != nil {
		t.Fatalf("fresh PutBotDevices(2->3) after renewal = %v", err)
	}

	// Case B: unvouched bot (epoch 0) -> renewal seeds epoch 1 -> stale (0->1) fails.
	b := &store.Agent{
		ID: "agt_ren_cv_b", UserID: botB.ID, Username: botB.Username, DisplayName: "Bot B",
		OwnerUserID: owner.ID, TokenHash: "hash_b1", TokenState: store.AgentTokenActive, CreatedBy: "admin",
	}
	if err := st.Agents().CreateAgent(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := st.Agents().SetAgentToken(ctx, b.ID, store.AgentTokenExpect{
		TokenHash: "hash_b1", State: store.AgentTokenActive, Revision: 0,
	}, "hash_b2", store.AgentTokenActive, nil, true, store.AgentIssuer{}); err != nil {
		t.Fatalf("SetAgentToken renew B: %v", err)
	}
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botB.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: 1, Devices: `[{"device_id":"DEVB"}]`, Signature: "sig_stale_b",
	}, 0, okProof); !errors.Is(err, store.ErrE2EEVersion) {
		t.Fatalf("stale PutBotDevices(0->1) after renewal = %v, want ErrE2EEVersion", err)
	}
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botB.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: 2, Devices: `[{"device_id":"DEVB"}]`, Signature: "sig_fresh_b",
	}, 1, okProof); err != nil {
		t.Fatalf("fresh PutBotDevices(1->2) after renewal = %v", err)
	}
	// Case C: a list already at the BIGINT limit is cleared on renewal and keeps that epoch as
	// its floor: the advance never overflows (or fails the renewal) and never lowers it.
	botC := &store.User{ID: "bot_ren_cv_c", Username: "agent-ren-cv-c", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: org}
	if err := st.Users().CreateUser(ctx, botC); err != nil {
		t.Fatal(err)
	}
	c := &store.Agent{
		ID: "agt_ren_cv_c", UserID: botC.ID, Username: botC.Username, DisplayName: "Bot C",
		OwnerUserID: owner.ID, TokenHash: "hash_c1", TokenState: store.AgentTokenActive, CreatedBy: "admin",
	}
	if err := st.Agents().CreateAgent(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().PutBotDevices(ctx, &store.E2EEBotDevices{
		TenantID: org, BotUserID: botC.ID, OwnerUserID: owner.ID, OwnerVersion: 1,
		Epoch: math.MaxInt64, Devices: `[{"device_id":"DEVC"}]`, Signature: "sig_c",
	}, 0, okProof); err != nil {
		t.Fatalf("PutBotDevices at the limit: %v", err)
	}
	if err := st.Agents().SetAgentToken(ctx, c.ID, store.AgentTokenExpect{
		TokenHash: "hash_c1", State: store.AgentTokenActive, Revision: 0,
	}, "hash_c2", store.AgentTokenActive, nil, true, store.AgentIssuer{}); err != nil {
		t.Fatalf("SetAgentToken renew C at the epoch limit: %v", err)
	}
	lists, err := st.E2EE().ListBotDevices(ctx, org, []string{botC.ID})
	if err != nil || len(lists) != 1 || lists[0].Epoch != math.MaxInt64 || lists[0].Devices != "[]" || lists[0].Signature != "" {
		t.Fatalf("list after renewal at the limit = %+v, %v; want cleared at epoch %d", lists, err, int64(math.MaxInt64))
	}
}
