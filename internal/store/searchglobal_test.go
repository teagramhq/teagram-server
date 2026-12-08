package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

// globalKey identifies one hit the way the cursor does, so a page sequence can
// be compared against a single-page read without depending on row contents.
type globalKey struct {
	peerType store.PeerType
	peerID   int64
	msgID    int64
}

func keysOf(hits []store.GlobalSearchHit) []globalKey {
	out := make([]globalKey, len(hits))
	for i, h := range hits {
		out[i] = globalKey{peerType: h.PeerType, peerID: h.PeerID, msgID: hitID(h)}
	}
	return out
}

func hitID(h store.GlobalSearchHit) int64 {
	if h.Post != nil {
		return h.Post.LocalID
	}
	return h.Owned.LocalID
}

func hitText(t *testing.T, h store.GlobalSearchHit) string {
	t.Helper()
	switch {
	case h.Post != nil:
		return h.Post.Message
	case h.Owned != nil:
		return h.Owned.Text
	default:
		t.Fatalf("hit %+v carries neither an owned row nor a post", h)
		return ""
	}
}

func searchGlobal(t *testing.T, s *store.Store, userID int64, q string, cursor *store.GlobalSearchCursor, limit int) []store.GlobalSearchHit {
	t.Helper()
	hits, err := s.SearchGlobal(context.Background(), userID, q, cursor, limit)
	if err != nil {
		t.Fatalf("search global: %v", err)
	}
	return hits
}

func TestSearchGlobalFTS5FindsOwnedMessagesInOrder(t *testing.T) {
	t.Parallel()
	s := open(t)
	alice := mustUser(t, s, "+15551329991")
	bob := mustUser(t, s, "+15551329992")

	first := send(t, s, bob, alice, "red fox crossing", 9991)
	second := send(t, s, bob, alice, "red fox sleeping", 9992)

	hits := searchGlobal(t, s, alice.ID, "red fox", nil, 10)
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2", len(hits))
	}
	if got := hitText(t, hits[0]); got != second.Text {
		t.Errorf("newest hit = %q, want %q", got, second.Text)
	}
	if got := hitText(t, hits[1]); got != first.Text {
		t.Errorf("older hit = %q, want %q", got, first.Text)
	}
	if misses := searchGlobal(t, s, alice.ID, "zzzz-no-such-message", nil, 10); len(misses) != 0 {
		t.Fatalf("no-match hits = %d, want 0", len(misses))
	}
}

func TestSearchEmailTokensMatchAcrossSearchEntryPoints(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551329981")
	peer := mustUser(t, s, "+15551329982")
	matched := send(t, s, owner, peer, "contact foo@example.com.", 9981)
	send(t, s, owner, peer, "contact foo example com", 9982)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	dateOwned(t, s, owner.ID, matched.LocalID, base.Add(2*time.Second))

	const channelID = int64(9983)
	seedGlobalSearchChannel(t, s, channelID, owner.ID, "Email results", owner.ID)
	seedGlobalSearchPost(t, s, channelID, 1, owner.ID, "contact foo@example.com.", base.Add(time.Second))
	seedGlobalSearchPost(t, s, channelID, 2, owner.ID, "contact foo example com", base.Add(3*time.Second))

	messages, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, "foo@example.com", 0, 10)
	if err != nil {
		t.Fatalf("search messages by email: %v", err)
	}
	if len(messages) != 1 || messages[0].LocalID != matched.LocalID {
		t.Fatalf("message email matches = %v, want only message %d", messages, matched.LocalID)
	}

	posts, err := s.SearchChannelPosts(ctx, owner.ID, channelID, "foo@example.com", 0, 10)
	if err != nil {
		t.Fatalf("search channel posts by email: %v", err)
	}
	if len(posts) != 1 || posts[0].LocalID != 1 {
		t.Fatalf("channel email matches = %v, want only post 1", posts)
	}

	hits := searchGlobal(t, s, owner.ID, "foo@example.com", nil, 10)
	want := []globalKey{
		{peerType: store.PeerTypeUser, peerID: peer.ID, msgID: matched.LocalID},
		{peerType: store.PeerTypeChannel, peerID: channelID, msgID: 1},
	}
	if got := keysOf(hits); !slices.Equal(got, want) {
		t.Fatalf("global email matches = %v, want ordered ids %v", got, want)
	}
}

func TestHyphenatedTokensMatchAcrossDialects(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551329961")
	peer := mustUser(t, s, "+15551329962")
	hyphenated := send(t, s, peer, owner, "red-fox crossing", 9961)
	separated := send(t, s, peer, owner, "red fox sleeping", 9962)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	dateOwned(t, s, owner.ID, hyphenated.LocalID, base.Add(time.Second))
	dateOwned(t, s, owner.ID, separated.LocalID, base.Add(2*time.Second))

	for _, test := range []struct {
		query string
		ids   []int64
	}{
		{query: "red-fox", ids: []int64{hyphenated.LocalID}},
		{query: "red fox", ids: []int64{separated.LocalID, hyphenated.LocalID}},
	} {
		messages, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, test.query, 0, 10)
		if err != nil {
			t.Fatalf("search messages for %q: %v", test.query, err)
		}
		messageIDs := make([]int64, len(messages))
		for i, message := range messages {
			messageIDs[i] = message.LocalID
		}
		if !slices.Equal(messageIDs, test.ids) {
			t.Fatalf("message search %q returned ids %v, want %v", test.query, messageIDs, test.ids)
		}

		hits := searchGlobal(t, s, owner.ID, test.query, nil, 10)
		globalIDs := keysOf(hits)
		wantGlobalIDs := make([]globalKey, len(test.ids))
		for i, id := range test.ids {
			wantGlobalIDs[i] = globalKey{peerType: store.PeerTypeUser, peerID: peer.ID, msgID: id}
		}
		if !slices.Equal(globalIDs, wantGlobalIDs) {
			t.Fatalf("global search %q returned ids %v, want %v", test.query, globalIDs, wantGlobalIDs)
		}
	}
}

func TestStructuredNumericAndURLTokensMatchAcrossSearchEntryPoints(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551329951")
	peer := mustUser(t, s, "+15551329952")
	const channelID = int64(9953)
	seedGlobalSearchChannel(t, s, channelID, owner.ID, "Structured token results", owner.ID)
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE channel_state SET next_local_id = $1 WHERE channel_id = $2`, 9, channelID); err != nil {
		t.Fatalf("advance search channel local id: %v", err)
	}
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	cases := []struct {
		name         string
		query        string
		message      string
		messageDecoy string
		channelPost  string
		channelDecoy string
	}{
		{
			name:    "decimal",
			query:   "12.34",
			message: "price 12.34 units", messageDecoy: "12 widgets and 34 bolts",
			channelPost: "price 12.34 units", channelDecoy: "12 widgets and 34 bolts",
		},
		{
			name:    "signed integer",
			query:   "-12",
			message: "temperature -12 degrees", messageDecoy: "temperature 12 degrees",
			channelPost: "temperature -12 degrees", channelDecoy: "temperature 12 degrees",
		},
		{
			name:    "positive signed integer",
			query:   "+12",
			message: "balance +12 units", messageDecoy: "balance 12 units",
			channelPost: "balance +12 units", channelDecoy: "balance 12 units",
		},
		{
			name:    "version",
			query:   "8.3.0",
			message: "release 8.3.0", messageDecoy: "release 8 3 0",
			channelPost: "release 8.3.0", channelDecoy: "release 8 3 0",
		},
		{
			name:    "url",
			query:   "https://example.com/path/index.html",
			message: "visit https://example.com/path/index.html now", messageDecoy: "visit https example com path index html now",
			channelPost: "visit https://example.com/path/index.html now", channelDecoy: "visit https example com path index html now",
		},
		{
			name:    "url scheme ignored when query is https",
			query:   "https://one.example.org/path/index.html",
			message: "visit http://one.example.org/path/index.html now", messageDecoy: "visit http one example org path index html now",
			channelPost: "visit http://one.example.org/path/index.html now", channelDecoy: "visit http one example org path index html now",
		},
		{
			name:    "url scheme ignored when query is http",
			query:   "http://two.example.org/path/index.html",
			message: "visit https://two.example.org/path/index.html now", messageDecoy: "visit https two example org path index html now",
			channelPost: "visit https://two.example.org/path/index.html now", channelDecoy: "visit https two example org path index html now",
		},
		{
			name:    "url host",
			query:   "example.net",
			message: "visit https://example.net/path/index.html now", messageDecoy: "visit example net path index html now",
			channelPost: "visit https://example.net/path/index.html now", channelDecoy: "visit example net path index html now",
		},
		{
			name:    "url path",
			query:   "/route/details.html",
			message: "visit https://other.example.com/route/details.html now", messageDecoy: "visit route details html now",
			channelPost: "visit https://other.example.com/route/details.html now", channelDecoy: "visit route details html now",
		},
		{
			name:    "slash compound yes no",
			query:   "yes/no",
			message: "answer yes/no", messageDecoy: "answer yes and /no",
			channelPost: "answer yes/no", channelDecoy: "answer yes and /no",
		},
		{
			name:    "slash compound fraction",
			query:   "3/4",
			message: "ratio 3/4", messageDecoy: "ratio 3 over /4",
			channelPost: "ratio 3/4", channelDecoy: "ratio 3 over /4",
		},
		{
			name:    "slash compound and or",
			query:   "and/or",
			message: "choose and/or", messageDecoy: "choose and with /or",
			channelPost: "choose and/or", channelDecoy: "choose and with /or",
		},
		{
			name:    "url followed by comma",
			query:   "then",
			message: "visit example.com,then continue", messageDecoy: "visit example.com later",
			channelPost: "visit example.com,then continue", channelDecoy: "visit example.com later",
		},
	}
	for i, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			messageDecoy := send(t, s, peer, owner, test.messageDecoy, int64(9954+i*4))
			message := send(t, s, peer, owner, test.message, int64(9955+i*4))
			messageDate := base.Add(time.Duration(i*5+2) * time.Second)
			dateOwned(t, s, owner.ID, messageDecoy.LocalID, messageDate.Add(time.Second))
			dateOwned(t, s, owner.ID, message.LocalID, messageDate)

			channelDecoyID := int64(i*2 + 1)
			channelPostID := channelDecoyID + 1
			seedGlobalSearchPost(t, s, channelID, channelDecoyID, owner.ID, test.channelDecoy, messageDate.Add(2*time.Second))
			seedGlobalSearchPost(t, s, channelID, channelPostID, owner.ID, test.channelPost, messageDate.Add(-time.Second))

			messages, err := s.SearchMessages(ctx, owner.ID, store.PeerTypeUser, peer.ID, test.query, 0, 10)
			if err != nil {
				t.Fatalf("search messages for %q: %v", test.query, err)
			}
			if len(messages) != 1 {
				t.Fatalf("message search %q returned %v, want only %d", test.query, messages, message.LocalID)
			}
			if messages[0].LocalID != message.LocalID {
				t.Fatalf("message search %q returned %d, want only %d", test.query, messages[0].LocalID, message.LocalID)
			}

			posts, err := s.SearchChannelPosts(ctx, owner.ID, channelID, test.query, 0, 10)
			if err != nil {
				t.Fatalf("search channel posts for %q: %v", test.query, err)
			}
			if len(posts) != 1 || posts[0].LocalID != channelPostID {
				t.Fatalf("channel search %q returned %v, want only post %d", test.query, posts, channelPostID)
			}

			hits := searchGlobal(t, s, owner.ID, test.query, nil, 10)
			want := []globalKey{
				{peerType: store.PeerTypeUser, peerID: peer.ID, msgID: message.LocalID},
				{peerType: store.PeerTypeChannel, peerID: channelID, msgID: channelPostID},
			}
			if got := keysOf(hits); !slices.Equal(got, want) {
				t.Fatalf("global search %q returned ids %v, want ordered ids %v", test.query, got, want)
			}
		})
	}
}

func TestSearchGlobalPageStartsWithOwnerScopedPostingCandidates(t *testing.T) {
	t.Parallel()
	if os.Getenv("TG_DIALECT") != "sqlite" {
		t.Skip("requires TG_DIALECT=sqlite query plans")
	}
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551329971")
	peer := mustUser(t, s, "+15551329972")
	commonMessage := send(t, s, peer, owner, "common global search token", 9971)
	ownerCommonIDs := make([]int64, 0, 65)
	ownerCommonIDs = append(ownerCommonIDs, commonMessage.LocalID)
	for i := range 64 {
		message := send(t, s, peer, owner, "common owner history token", int64(20000+i))
		ownerCommonIDs = append(ownerCommonIDs, message.LocalID)
	}
	for i := range 32 {
		foreignOwner := mustUser(t, s, "+1555133"+fmt.Sprintf("%04d", i))
		foreignPeer := mustUser(t, s, "+1555134"+fmt.Sprintf("%04d", i))
		send(t, s, foreignPeer, foreignOwner, "common global search token", int64(10000+i))
	}
	const channelID = int64(9984)
	seedGlobalSearchChannel(t, s, channelID, owner.ID, "Common term results", owner.ID)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := range 64 {
		seedGlobalSearchPost(t, s, channelID, int64(i+1), owner.ID, "common channel history token", base.Add(time.Duration(i)*time.Second))
	}
	rareMessage := send(t, s, peer, owner, "rare global search token", 9972)
	querySource, err := os.ReadFile("sqlite/queries/SearchGlobalPage.sql")
	if err != nil {
		t.Fatalf("read SQLite global search query: %v", err)
	}
	argument := regexp.MustCompile(`sqlc\.arg\(([a-z_]+)\)`)
	argumentNames := argument.FindAllStringSubmatch(string(querySource), -1)
	query := argument.ReplaceAllString(string(querySource), "?")
	values := map[string]any{
		"owner_id": owner.ID, "query": "common", "has_cursor": false,
		"tie_lo": time.Unix(0, 0), "tie_hi": time.Unix(0, 0),
		"offset_peer_type": int16(0), "offset_peer_id": int64(0), "offset_id": int64(0),
		"channel_ids": []int64{channelID}, "lim": int32(10),
	}
	for _, term := range []string{"common", "rare", "absent", "common absentterm"} {
		values["query"] = term
		hits := searchGlobal(t, s, owner.ID, term, nil, 10)
		switch term {
		case "common":
			if len(hits) != 10 {
				t.Fatalf("global search %q returned %d hits, want 10", term, len(hits))
			}
			for _, hit := range hits {
				if hit.PeerID != peer.ID || !slices.Contains(ownerCommonIDs, hitID(hit)) {
					t.Fatalf("common search escaped owner's history: hit=%+v", hit)
				}
			}
		case "rare":
			if len(hits) != 1 {
				t.Fatalf("global search %q returned %d hits, want 1", term, len(hits))
			}
			if hitID(hits[0]) != rareMessage.LocalID {
				t.Fatalf("global search %q returned message %d, want owner's message %d", term, hitID(hits[0]), rareMessage.LocalID)
			}
		default:
			if len(hits) != 0 {
				t.Fatalf("global search %q returned %d hits, want 0", term, len(hits))
			}
		}
		args := make([]any, len(argumentNames))
		for i, match := range argumentNames {
			args[i] = values[match[1]]
		}
		rows, err := store.QueryStoreSQLForTest(ctx, s, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain global search page for %q: %v", term, err)
		}
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatalf("scan global search query plan for %q: %v", term, err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("read global search query plan for %q: %v", term, err)
		}
		rows.Close()
		plan := strings.Join(details, "\n")
		for _, access := range []string{
			"SEARCH p USING COVERING INDEX _sqlite_message_search_postings_owner_lexeme_idx (owner_id=? AND lexeme=?)",
			"SEARCH p USING COVERING INDEX _sqlite_channel_message_search_postings_channel_lexeme_idx (channel_id=? AND lexeme=?)",
		} {
			if !strings.Contains(plan, access) {
				t.Fatalf("global search %q does not use scoped posting lookup %q:\n%s", term, access, plan)
			}
		}
		if term == "common absentterm" {
			for _, access := range []string{
				"SEARCH probe USING COVERING INDEX _sqlite_message_search_postings_owner_lexeme_idx (owner_id=? AND lexeme=?)",
				"SEARCH probe USING COVERING INDEX _sqlite_channel_message_search_postings_channel_lexeme_idx (channel_id=? AND lexeme=?)",
			} {
				if !strings.Contains(plan, access) {
					t.Fatalf("mixed common-and-absent search %q does not preflight with %q:\n%s", term, access, plan)
				}
			}
			if strings.Contains(plan, "USE TEMP B-TREE FOR GROUP BY") {
				t.Fatalf("mixed common-and-absent search %q groups the common posting list:\n%s", term, plan)
			}
		}
	}
}

// dateOwned pins an owned row's date so a test can assert an order that does not
// depend on how fast the seed ran. Both search arms sort on whole seconds, so a
// seed that lands every row in one second only ever exercises the tie-breakers.
func dateOwned(t *testing.T, s *store.Store, ownerID, localID int64, at time.Time) {
	t.Helper()
	if err := store.ExecStoreSQLForTest(context.Background(), s,
		`UPDATE messages SET date = $1 WHERE owner_id = $2 AND local_id = $3`, at, ownerID, localID); err != nil {
		t.Fatalf("set owned date: %v", err)
	}
}

func seedGlobalSearchChannel(t *testing.T, s *store.Store, channelID, creatorID int64, title string, members ...int64) {
	t.Helper()
	ctx := context.Background()
	if err := store.ExecStoreSQLForTest(ctx, s,
		`INSERT INTO channels (id, title, creator_id, megagroup, publicly_discoverable)
		 VALUES ($1, $2, $3, false, false)`, channelID, title, creatorID); err != nil {
		t.Fatalf("insert search channel: %v", err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES ($1, 1, 2)`, channelID); err != nil {
		t.Fatalf("insert search channel state: %v", err)
	}
	for _, userID := range members {
		role := int32(0)
		if userID == creatorID {
			role = 2
		}
		if err := store.ExecStoreSQLForTest(ctx, s,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id)
			 VALUES ($1, $2, $3, 1, 0)`, channelID, userID, role); err != nil {
			t.Fatalf("insert search channel member %d: %v", userID, err)
		}
	}
}

func seedGlobalSearchPost(t *testing.T, s *store.Store, channelID, localID, authorID int64, text string, at time.Time) {
	t.Helper()
	if err := store.ExecStoreSQLForTest(context.Background(), s,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, date, message)
		 VALUES ($1, $2, $3, $4, $5)`, channelID, localID, authorID, at, text); err != nil {
		t.Fatalf("insert search channel post: %v", err)
	}
}

// A caller in a 1:1, a chat and a channel gets hits from all three in one page,
// newest-first, each carrying the peer it belongs to.
func TestSearchGlobalUnionsEveryPeerKind(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15551320001")
	bob := mustUser(t, s, "+15551320002")

	dm := send(t, s, bob, alice, "the deadline is monday", 9001)
	chat, err := s.CreateChat(ctx, alice.ID, "Team", []int64{bob.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	chatText := "chat deadline moved"
	chatLocalID := int64(9002)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := store.ExecStoreSQLForTest(ctx, s,
		`INSERT INTO messages (owner_id, local_id, peer_id, from_id, date, message, "out", peer_type)
		 VALUES ($1, $2, $3, $4, $5, $6, false, $7)`,
		alice.ID, chatLocalID, chat.ID, bob.ID, base.Add(time.Second), chatText, store.PeerTypeChat,
	); err != nil {
		t.Fatalf("insert chat copy: %v", err)
	}
	const channelID = int64(9003)
	seedGlobalSearchChannel(t, s, channelID, alice.ID, "News", alice.ID)
	seedGlobalSearchPost(t, s, channelID, 1, alice.ID, "channel deadline notice", base)
	// A post nobody searched for, so a match is never just "everything".
	seedGlobalSearchPost(t, s, channelID, 2, alice.ID, "unrelated chatter", base.Add(3*time.Second))
	dateOwned(t, s, alice.ID, dm.PeerLocalID, base.Add(2*time.Second))

	hits := searchGlobal(t, s, alice.ID, "deadline", nil, 20)
	if len(hits) != 3 {
		t.Fatalf("hits = %d, want 3: %+v", len(hits), keysOf(hits))
	}
	want := []struct {
		peerType store.PeerType
		peerID   int64
		text     string
	}{
		{store.PeerTypeUser, bob.ID, "the deadline is monday"},
		{store.PeerTypeChat, chat.ID, "chat deadline moved"},
		{store.PeerTypeChannel, channelID, "channel deadline notice"},
	}
	for i, w := range want {
		if hits[i].PeerType != w.peerType || hits[i].PeerID != w.peerID || hitText(t, hits[i]) != w.text {
			t.Errorf("hit %d = %v/%d %q, want %v/%d %q",
				i, hits[i].PeerType, hits[i].PeerID, hitText(t, hits[i]), w.peerType, w.peerID, w.text)
		}
	}
	if hits[2].Post == nil || hits[0].Owned == nil || hits[1].Owned == nil {
		t.Errorf("arms mixed up: %+v", hits)
	}
}

// The channel arm is membership-gated, not merely peer-scoped: a non-member and
// a banned member get the same empty channel result, and a caller in no dialogs
// at all gets an empty page rather than an error.
func TestSearchGlobalGatesChannelPostsOnUnbannedMembership(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551320011")
	member := mustUser(t, s, "+15551320012")
	outsider := mustUser(t, s, "+15551320013")

	const channelID = int64(9101)
	seedGlobalSearchChannel(t, s, channelID, owner.ID, "Ops", owner.ID, member.ID)
	seedGlobalSearchPost(t, s, channelID, 1, owner.ID, "deadline for the migration", time.Now())
	// The member also has a 1:1 hit, so a lost channel arm is visible as the
	// channel row disappearing rather than as an empty response.
	send(t, s, member, owner, "deadline in dm", 9102)

	if hits := searchGlobal(t, s, member.ID, "deadline", nil, 20); len(hits) != 2 {
		t.Fatalf("member hits = %d, want 2 (channel post + dm): %+v", len(hits), keysOf(hits))
	}
	if hits := searchGlobal(t, s, outsider.ID, "deadline", nil, 20); len(hits) != 0 {
		t.Fatalf("outsider hits = %+v, want none", keysOf(hits))
	}

	until := time.Now().Add(time.Hour)
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE channel_participants SET banned_until = $1 WHERE channel_id = $2 AND user_id = $3`,
		until, channelID, member.ID,
	); err != nil {
		t.Fatalf("ban: %v", err)
	}
	hits := searchGlobal(t, s, member.ID, "deadline", nil, 20)
	if len(hits) != 1 || hits[0].PeerType != store.PeerTypeUser {
		t.Fatalf("banned member hits = %+v, want only the dm", keysOf(hits))
	}
}

// A page whose every row is deleted between the key read and the body read is
// refilled from the rows behind it, not returned empty. An empty page ends the
// client's page sequence, so answering one here would silently drop every match
// older than the page that lost its rows.
func TestSearchGlobalRefillsAPageEmptiedBetweenReads(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15551320031")
	bob := mustUser(t, s, "+15551320032")

	send(t, s, bob, alice, "deadline one", 9301)
	send(t, s, bob, alice, "deadline two", 9302)
	send(t, s, bob, alice, "deadline three", 9303)

	// The newest row is what a limit=1 page names; delete it in the window
	// between the two reads, once, so the first attempt hydrates nothing.
	newest, err := s.SearchGlobal(ctx, alice.ID, "deadline", nil, 1)
	if err != nil || len(newest) != 1 {
		t.Fatalf("baseline page: %d hits, err %v", len(newest), err)
	}
	if hitText(t, newest[0]) != "deadline three" {
		t.Fatalf("baseline page = %q, want the newest row", hitText(t, newest[0]))
	}
	newestID := hitID(newest[0])

	var once sync.Once
	store.SetSearchPageHook(s, func() {
		once.Do(func() {
			if err := store.ExecStoreSQLForTest(ctx, s,
				`UPDATE messages SET deleted = true WHERE owner_id = $1 AND local_id = $2`,
				alice.ID, newestID); err != nil {
				t.Errorf("delete newest: %v", err)
			}
		})
	})
	defer store.SetSearchPageHook(s, nil)

	hits := searchGlobal(t, s, alice.ID, "deadline", nil, 1)
	if len(hits) != 1 {
		t.Fatalf("refilled page = %d hits, want the row behind the deleted one", len(hits))
	}
	if got := hitText(t, hits[0]); got != "deadline two" {
		t.Fatalf("refilled page = %q, want %q", got, "deadline two")
	}
}

// Running out of refills must not answer the way true exhaustion does. A client
// stops on an empty page, so returning one here would abandon the authorized
// matches still behind the cursor; the condition is transient, so it has to
// surface as a retryable failure.
func TestSearchGlobalRefillCapReportsContentionNotExhaustion(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15551320041")
	bob := mustUser(t, s, "+15551320042")

	// Four authorized hits, paged one at a time, with every selected row deleted
	// in the window between the key read and the body read. The cap is reached
	// with hits still behind the cursor.
	for i := range 4 {
		send(t, s, bob, alice, "deadline", int64(9401+i))
	}
	store.SetSearchPageHook(s, func() {
		if err := store.ExecStoreSQLForTest(ctx, s,
			`UPDATE messages SET deleted = true
			   WHERE owner_id = $1 AND deleted = false
			     AND local_id = (SELECT max(local_id) FROM messages
			                      WHERE owner_id = $1 AND deleted = false)`,
			alice.ID); err != nil {
			t.Errorf("delete selected row: %v", err)
		}
	})
	defer store.SetSearchPageHook(s, nil)

	_, err := s.SearchGlobal(ctx, alice.ID, "deadline", nil, 1)
	if !errors.Is(err, store.ErrSearchContended) {
		t.Fatalf("cap reached: err = %v, want ErrSearchContended rather than an empty page", err)
	}

	// With the contention gone the same call answers normally again, so the
	// failure really was transient rather than a dead end.
	store.SetSearchPageHook(s, nil)
	hits, err := s.SearchGlobal(ctx, alice.ID, "deadline", nil, 1)
	if err != nil {
		t.Fatalf("after contention: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("after contention: %d hits, want the row still behind the cursor", len(hits))
	}
}

// A row committed after the first page's keys are read becomes visible to later
// cursor pages. It may be served at most once and must not perturb the rows
// that existed when the sequence started.
func TestSearchGlobalLateCommitPerturbsNoSnapshotRow(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15551320051")
	bob := mustUser(t, s, "+15551320052")

	for i := range 3 {
		send(t, s, bob, alice, "deadline snapshot", int64(9501+i))
	}
	snapshot := searchGlobal(t, s, alice.ID, "deadline", nil, 10)
	if len(snapshot) != 3 {
		t.Fatalf("snapshot = %d hits, want 3", len(snapshot))
	}
	lateDate := time.Unix(snapshot[len(snapshot)-1].Rate-1, 0).UTC()
	var once sync.Once
	store.SetSearchPageHook(s, func() {
		once.Do(func() {
			if err := store.ExecStoreSQLForTest(ctx, s,
				`INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, "out", date)
				 VALUES ($1, $2, 1, $3, $3, 'deadline late commit', false, $4)`,
				alice.ID, int64(9000), bob.ID, lateDate,
			); err != nil {
				t.Errorf("insert late row: %v", err)
			}
		})
	})
	defer store.SetSearchPageHook(s, nil)

	// The hook commits the row after page 1's key query, so page 1 cannot
	// include it but subsequent pages can.
	page := searchGlobal(t, s, alice.ID, "deadline", nil, 1)
	if len(page) != 1 {
		t.Fatalf("page 1 = %d hits, want 1", len(page))
	}
	cursor := &store.GlobalSearchCursor{
		Rate: page[0].Rate, PeerType: page[0].PeerType, PeerID: page[0].PeerID, MsgID: hitID(page[0]),
	}

	seen := map[globalKey]int{}
	order := []store.GlobalSearchHit{page[0]}
	for range 10 {
		next := searchGlobal(t, s, alice.ID, "deadline", cursor, 1)
		if len(next) == 0 {
			break
		}
		order = append(order, next[0])
		cursor = &store.GlobalSearchCursor{
			Rate: next[0].Rate, PeerType: next[0].PeerType, PeerID: next[0].PeerID, MsgID: hitID(next[0]),
		}
	}
	for _, h := range order {
		seen[globalKey{peerType: h.PeerType, peerID: h.PeerID, msgID: hitID(h)}]++
	}

	// Every row that existed when the sequence started is served exactly once.
	for i, want := range keysOf(snapshot) {
		if seen[want] != 1 {
			t.Errorf("snapshot row %d (%+v) served %d times, want exactly once", i, want, seen[want])
		}
	}
	// The late row is delivered, once. Its date puts it behind the cursor, so it
	// is admitted the moment it commits — that is the anomaly, and asserting it
	// is served exactly once is what keeps this test honest: it proves the case
	// really occurs rather than quietly never arising, and that the accepted
	// bound on it holds.
	late := 0
	for _, h := range order {
		if hitText(t, h) == "deadline late commit" {
			late++
		}
	}
	if late != 1 {
		t.Errorf("late row served %d times, want exactly once (delivered, never duplicated)", late)
	}
	// And the snapshot rows keep their order among themselves.
	var got []globalKey
	for _, h := range order {
		k := globalKey{peerType: h.PeerType, peerID: h.PeerID, msgID: hitID(h)}
		for _, s := range keysOf(snapshot) {
			if k == s {
				got = append(got, k)
			}
		}
	}
	for i, want := range keysOf(snapshot) {
		if i >= len(got) || got[i] != want {
			t.Fatalf("snapshot order changed: got %+v, want %+v", got, keysOf(snapshot))
		}
	}
}

// Paging to exhaustion one row at a time yields exactly the rows a single large
// page yields, in the same order: no duplicate, no skip, across three peer kinds
// whose id spaces are not comparable and whose dates collide.
func TestSearchGlobalCursorPagesEachHitExactlyOnce(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	alice := mustUser(t, s, "+15551320021")
	bob := mustUser(t, s, "+15551320022")

	for i := range 3 {
		send(t, s, bob, alice, "deadline dm", int64(9200+i))
	}
	chat, err := s.CreateChat(ctx, alice.ID, "Team", []int64{bob.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	for i := range 3 {
		if err := store.ExecStoreSQLForTest(ctx, s,
			`INSERT INTO messages (owner_id, local_id, peer_id, from_id, message, "out", peer_type)
			 VALUES ($1, $2, $3, $4, 'deadline chat', false, $5)`,
			alice.ID, int64(9300+i), chat.ID, bob.ID, store.PeerTypeChat,
		); err != nil {
			t.Fatalf("insert chat copy %d: %v", i, err)
		}
	}
	const firstChannelID = int64(9201)
	const secondChannelID = int64(9202)
	seedGlobalSearchChannel(t, s, firstChannelID, alice.ID, "First", alice.ID)
	seedGlobalSearchChannel(t, s, secondChannelID, alice.ID, "Second", alice.ID)
	for i := range 3 {
		seedGlobalSearchPost(t, s, firstChannelID, int64(i+1), alice.ID, "deadline post", time.Now())
		seedGlobalSearchPost(t, s, secondChannelID, int64(i+1), alice.ID, "deadline post", time.Now())
	}
	// Half the rows share one second, so the tie-breakers carry the ordering for
	// them; the other half are spread out so date ordering carries it.
	tie := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE messages SET date = $1 WHERE owner_id = $2 AND local_id % 2 = 0`, tie, alice.ID); err != nil {
		t.Fatalf("collide owned dates: %v", err)
	}
	if err := store.ExecStoreSQLForTest(ctx, s,
		`UPDATE channel_messages SET date = $1 WHERE channel_id = $2`, tie, firstChannelID); err != nil {
		t.Fatalf("collide post dates: %v", err)
	}

	full := searchGlobal(t, s, alice.ID, "deadline", nil, 100)
	if len(full) != 12 {
		t.Fatalf("single page = %d hits, want 12: %+v", len(full), keysOf(full))
	}

	var paged []store.GlobalSearchHit
	var cursor *store.GlobalSearchCursor
	for range len(full) + 1 {
		page := searchGlobal(t, s, alice.ID, "deadline", cursor, 1)
		if len(page) == 0 {
			break
		}
		if len(page) != 1 {
			t.Fatalf("limit=1 page returned %d hits", len(page))
		}
		paged = append(paged, page[0])
		cursor = &store.GlobalSearchCursor{
			Rate: page[0].Rate, PeerType: page[0].PeerType, PeerID: page[0].PeerID, MsgID: hitID(page[0]),
		}
	}

	wantKeys, gotKeys := keysOf(full), keysOf(paged)
	if len(gotKeys) != len(wantKeys) {
		t.Fatalf("paged %d hits, want %d\npaged: %+v\nfull:  %+v", len(gotKeys), len(wantKeys), gotKeys, wantKeys)
	}
	for i := range wantKeys {
		if gotKeys[i] != wantKeys[i] {
			t.Fatalf("page sequence diverges at %d: got %+v, want %+v", i, gotKeys[i], wantKeys[i])
		}
	}
	seen := map[globalKey]bool{}
	for _, k := range gotKeys {
		if seen[k] {
			t.Fatalf("key %+v served twice", k)
		}
		seen[k] = true
	}
}
