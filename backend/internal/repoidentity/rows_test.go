package repoidentity

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

func rowOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rowExec(t *testing.T, db *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), query, args...)
	rowOK(t, err)
}

func rowInventory(t *testing.T, db *pgxpool.Pool) map[rowKey]observation {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	rowOK(t, err)
	defer tx.Rollback(t.Context())
	rows, err := scanRows(t.Context(), tx)
	rowOK(t, err)
	out := make(map[rowKey]observation)
	for _, o := range rows {
		if _, exists := out[o.Key]; exists {
			t.Fatalf("duplicate %s %s", o.Key.Table, o.Key)
		}
		out[o.Key] = o
	}
	return out
}

func TestTables_MatchSchema(t *testing.T) {
	db := pgtest.NewPool(t)
	// Discover names independently of 0133. Also include tables with a
	// nullable identity column so extra targets cannot escape the check.
	rows, err := db.Query(t.Context(), `
	SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity,
		ARRAY(SELECT a.attname::text || ':' || typ.typname FROM pg_constraint p
			CROSS JOIN LATERAL unnest(p.conkey) WITH ORDINALITY k(num,ord)
			JOIN pg_attribute a ON a.attrelid=p.conrelid AND a.attnum=k.num
			JOIN pg_type typ ON typ.oid=a.atttypid
			WHERE p.conrelid=c.oid AND p.contype='p' ORDER BY ord),
		ARRAY(SELECT a.attname::text || ':' || typ.typname || CASE WHEN a.attnotnull THEN '' ELSE '?' END
			FROM pg_attribute a JOIN pg_type typ ON typ.oid=a.atttypid
			WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attname),
		ARRAY(SELECT pg_get_constraintdef(f.oid) FROM pg_constraint f WHERE f.contype='f' AND f.conrelid=c.oid AND f.convalidated),
		ARRAY(SELECT tgname::text FROM pg_trigger WHERE tgrelid=c.oid AND NOT tgisinternal AND tgenabled='O'
			AND tgfoid IN ('fishhawk_set_updated_at()'::regprocedure,'fishhawk_keep_repo_bind_time()'::regprocedure) ORDER BY tgname)
	FROM pg_class c WHERE c.relnamespace='public'::regnamespace AND c.relkind='r'
	AND EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid=c.oid AND
		(a.attname IN ('repo','repository','subject_repo') OR (a.attname='repository_id' AND NOT a.attnotnull)))`)
	rowOK(t, err)
	defer rows.Close()
	clocks := map[string]string{
		"decision_index": "decided_at", "captain_read_watermarks": "updated_at", "crew_messages": "sent_at",
		"user_report_cursors": "updated_at", "alert_incidents": "first_seen_at", "merge_candidate_queue_entries": "enqueued_at",
		"specialist_jobs": "requested_at", "merge_queue_verdicts": "recorded_at", "watch_seats": "attached_at",
		"merge_base_occupancies": "occupied_since", "merge_windows": "opened_at", "captain_requests": "raised_at",
		"merge_queue_external_advances": "observed_at",
	}
	noRLS := strings.Fields("repo_acl_entries alert_incidents merge_candidate_queue_entries specialist_jobs merge_base_occupancies merge_windows merge_queue_external_advances")
	setters := strings.Fields("runs campaigns repo_acl_entries merge_candidate_queue_entries merge_queue_trains")
	var count, own, forced, guarded int
	for rows.Next() {
		var name string
		var enabled, force bool
		var pk, cols, fks, triggers []string
		rowOK(t, rows.Scan(&name, &enabled, &force, &pk, &cols, &fks, &triggers))
		s, ok := tableFor(name)
		if !ok {
			t.Fatalf("missing table %s", name)
		}
		count++
		if s.ownAccount {
			own++
		}
		if force {
			forced++
		}
		if force != enabled || force == slices.Contains(noRLS, name) {
			t.Errorf("%s RLS %v/%v", name, enabled, force)
		}
		if slices.Contains(setters, name) {
			guarded++
			if !slices.Equal(triggers, []string{name + "_set_updated_at", "zz_repo_bind_time"}) {
				t.Errorf("%s triggers %v", name, triggers)
			}
		} else if len(triggers) != 0 {
			t.Errorf("%s unexpected triggers %v", name, triggers)
		}
		if !slices.Contains(fks, "FOREIGN KEY (repository_id) REFERENCES repositories(id)") || !slices.Contains(cols, "repository_id:uuid?") {
			t.Errorf("%s missing nullable FK", name)
		}
		var wantPK []string
		for _, c := range s.keyColumns(&rowKey{}) {
			kind := map[reflect.Type]string{reflect.TypeOf(new(uuid.UUID)): "uuid", reflect.TypeOf(new(int64)): "int8", reflect.TypeOf(new(string)): "text"}
			wantPK = append(wantPK, c.name+":"+kind[reflect.TypeOf(c.ptr)])
		}
		if !slices.Equal(pk, wantPK) {
			t.Errorf("%s PK %v want %v", name, pk, wantPK)
		}
		clock := clocks[name]
		if clock == "" {
			clock = "created_at"
		}
		if s.clock != clock || !slices.Contains(cols, clock+":timestamptz") {
			t.Errorf("%s clock %s want %s", name, s.clock, clock)
		}
		types := map[string]string{"repo": "text", "subject_repo": "text?", "repository": "text", "account_id": "uuid?",
			"runner_kind": "text", "installation_id": "int8?", "installation_ref": "text?", "provider": "text",
			"run_id": "uuid", "issue_ref": "text", "decision_record_id": "text"}
		if name == "refinement_drafts" {
			types["repo"] = "text?"
		}
		if name == "alert_incidents" || name == "crew_messages" {
			types["run_id"] = "uuid?"
		}
		var got, want []string
		for _, col := range cols {
			n, _, _ := strings.Cut(col, ":")
			if _, ok := types[n]; ok && n != s.pk {
				got = append(got, col)
			}
		}
		for _, c := range s.facts(&rowFacts{}) {
			if c.name != s.clock {
				want = append(want, c.name+":"+types[c.name])
			}
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s facts %v want %v", name, got, want)
		}
		parent := ""
		for _, fk := range fks {
			switch {
			case strings.HasPrefix(fk, "FOREIGN KEY (draft_id) REFERENCES refinement_drafts(id)"):
				parent = "refinement_drafts"
			case strings.HasPrefix(fk, "FOREIGN KEY (run_id) REFERENCES runs(id)") && name != "crew_messages":
				parent = "runs"
			}
		}
		if s.parent != parent {
			t.Errorf("%s parent %q want %q", name, s.parent, parent)
		}
	}
	rowOK(t, rows.Err())
	if count != 19 || count != len(tables()) || own != 16 || forced != 12 || guarded != 5 {
		t.Errorf("matrix tables=%d registry=%d account=%d forced=%d setters=%d", count, len(tables()), own, forced, guarded)
	}
}

const rowRunSQL = `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,runner_kind,installation_ref,installation_id,account_id,repository_id,created_at)
	VALUES($1,'Acme/Listed','wf','sha','cli',$2,$3,$4,$5,$6,'2025-01-01 UTC')`

const rowCrewSQL = `INSERT INTO crew_messages(sent_sequence,sent_entry_hash,repository,run_id,issue_ref,decision_record_id,message_type,
	sender_role,recipient_role,thread_root_sequence,state,sent_at,last_applied_sequence)
	VALUES($1,'hash',$2,$3,$4,$5,'question','sender','recipient',1,'open',now(),1)`

func checkHints(t *testing.T, o observation, provider, scope, reason string, acct *uuid.UUID) {
	t.Helper()
	h := o.effectiveHints()
	if h.Provider != provider || h.Scope.Ref() != scope || h.Reason != reason || !reflect.DeepEqual(h.AccountID, acct) {
		t.Fatalf("hints %q/%q/%q/%v want %q/%q/%q/%v", h.Provider, h.Scope.Ref(), h.Reason, h.AccountID, provider, scope, reason, acct)
	}
}

func TestStore_EffectiveHints(t *testing.T) {
	db := pgtest.NewPool(t)
	for _, tc := range []struct {
		name, kind              string
		ref                     *string
		number                  *int64
		provider, scope, reason string
	}{
		{"nil", "local", nil, nil, "github", "", ""},
		{"empty", "github_actions", new(""), nil, "github", "", ""},
		{"zero", "local", nil, new(int64(0)), "github", "", ""},
		{"fallback", "local", nil, new(int64(7)), "github", "7", ""},
		{"emptyFallback", "local", new(""), new(int64(7)), "github", "7", ""},
		{"ref", "local", new("7"), nil, "github", "7", ""},
		{"agree", "github_actions", new("7"), new(int64(7)), "github", "7", ""},
		{"gitlabCI", "gitlab_ci", nil, nil, "gitlab", "", ""},
		{"gitlabCIEmpty", "gitlab_ci", new(""), new(int64(0)), "gitlab", "", ""},
		{"gitlabCIRef", "gitlab_ci", new("gitlab:9"), nil, "gitlab", "gitlab:9", ""},
		{"gitlabRefLocal", "local", new("gitlab:9"), nil, "gitlab", "gitlab:9", ""},
		{"gitlabRefDefault", "github_actions", new("gitlab:9"), nil, "gitlab", "gitlab:9", ""},
		{"ciVsBare", "gitlab_ci", new("7"), nil, "", "", "gitlab_ci with GitHub installation"},
		{"ciVsBigint", "gitlab_ci", nil, new(int64(7)), "", "", "gitlab_ci with GitHub installation"},
		{"refVsBigint", "local", new("7"), new(int64(8)), "", "", "conflicting installations"},
		{"gitlabVsBigint", "local", new("gitlab:7"), new(int64(7)), "", "", "conflicting installations"},
		{"negative", "local", nil, new(int64(-1)), "", "", "negative installation"},
		{"alias", "local", new("07"), nil, "", "", "noncanonical installation ref"},
		{"gitlabAlias", "local", new("gitlab:09"), nil, "", "", "noncanonical installation ref"},
		{"signed", "local", new("+7"), nil, "", "", "noncanonical installation ref"},
		{"space", "local", new("7 "), nil, "", "", "noncanonical installation ref"},
		{"gitlabZero", "local", new("gitlab:0"), nil, "", "", "invalid installation ref"},
		{"gitlabNegative", "local", new("gitlab:-1"), nil, "", "", "invalid installation ref"},
		{"bareZero", "local", new("0"), nil, "", "", "invalid installation ref"},
		{"nonnumeric", "local", new("abc"), nil, "", "", "invalid installation ref"},
		{"overflow", "local", new("9223372036854775808"), nil, "", "", "invalid installation ref"},
		{"scheme", "local", new("other:9"), nil, "", "", "invalid installation ref"},
		{"prefixed", "local", new("github:9"), nil, "", "", "invalid installation ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			rowExec(t, db, rowRunSQL, id, tc.kind, tc.ref, tc.number, nil, nil)
			o := rowInventory(t, db)[rowKey{Table: "runs", ID: id}]
			var n pgtype.Int8
			if tc.number != nil {
				n = pgtype.Int8{Int64: *tc.number, Valid: true}
			}
			if o.RunnerKind != tc.kind || !reflect.DeepEqual(o.Ref, tc.ref) || o.InstallationID != n || o.Version == "" || o.Repo == nil || *o.Repo != "Acme/Listed" {
				t.Fatalf("raw provenance lost: %+v", o)
			}
			checkHints(t, o, tc.provider, tc.scope, tc.reason, nil)
		})
	}
	t.Run("campaignKinds", func(t *testing.T) {
		for _, kind := range []string{"", "local", "github_actions", "gitlab_ci"} {
			id := uuid.New()
			rowExec(t, db, "INSERT INTO campaigns(id,repo,epic_ref,runner_kind) VALUES($1,'a/b','issue:1',$2)", id, kind)
			want := ""
			if kind == "gitlab_ci" {
				want = "gitlab"
			}
			checkHints(t, rowInventory(t, db)[rowKey{Table: "campaigns", ID: id}], want, "", "", nil)
		}
	})
	t.Run("acl", func(t *testing.T) {
		for _, p := range []string{"github", "gitlab"} {
			id := uuid.New()
			rowExec(t, db, "INSERT INTO repo_acl_entries(id,provider,subject,repo,permission) VALUES($1,$2,'user','a/b','read')", id, p)
			checkHints(t, rowInventory(t, db)[rowKey{Table: "repo_acl_entries", ID: id}], p, "", "", nil)
		}
	})
	for _, tc := range []struct {
		name                    string
		number                  any
		provider, scope, reason string
	}{
		{"windowNull", nil, "", "", ""}, {"windowPositive", 8, "github", "8", ""},
		{"windowInvalid", 0, "", "", "invalid window installation"}, {"windowNegative", -8, "", "", "invalid window installation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			rowExec(t, db, `INSERT INTO merge_windows(id,repo,base_ref,pr_number,pr_url,installation_id,opened_by,wait_bound_seconds,open_bound_seconds)
				VALUES($1,'a/b',$2,1,'fake',$3,'user',1,1)`, id, tc.name, tc.number)
			checkHints(t, rowInventory(t, db)[rowKey{Table: "merge_windows", ID: id}], tc.provider, tc.scope, tc.reason, nil)
		})
	}
	t.Run("unknown", func(t *testing.T) {
		id := uuid.New()
		rowExec(t, db, "INSERT INTO merge_queue_trains(id,repo,base_ref) VALUES($1,'a/b','main')", id)
		checkHints(t, rowInventory(t, db)[rowKey{Table: "merge_queue_trains", ID: id}], "", "", "", nil)
	})
	t.Run("crewExclusive", func(t *testing.T) {
		rowExec(t, db, rowCrewSQL, 1, "a/b", nil, "", "")
		rowExec(t, db, rowCrewSQL, 2, "", nil, "issue:1", "")
		m := rowInventory(t, db)
		checkHints(t, m[rowKey{Table: "crew_messages", Sequence: 1}], "", "", "", nil)
		checkHints(t, m[rowKey{Table: "crew_messages", Sequence: 2}], "", "", "no repository text", nil)
	})
	t.Run("filingPinned", func(t *testing.T) {
		id := seedFiling(t, db, nil, nil, nil)
		m := rowInventory(t, db)
		checkHints(t, m[rowKey{Table: "refinement_drafts", ID: id}], "", "", "no repository text", nil)
		checkHints(t, m[rowKey{Table: "refinement_filing_sessions", ID: id}], "", "", "", nil)
	})
	t.Run("jobNoText", func(t *testing.T) {
		id := uuid.New()
		rowExec(t, db, `INSERT INTO specialist_jobs(id,kind,state,requester_seat,requester_actor_kind,requester_subject,subject_run_id,inputs,requested_sequence)
			VALUES($1,'inventory','queued','operator','user','me',$2,'{}',1)`, id, uuid.New())
		checkHints(t, rowInventory(t, db)[rowKey{Table: "specialist_jobs", ID: id}], "", "", "no repository text", nil)
	})
	t.Run("unsupported", func(t *testing.T) {
		checkHints(t, observation{rowFacts: rowFacts{Key: rowKey{Table: "unlisted"}, Repo: new("a/b")}}, "", "", "unsupported table", nil)
	})
}

func seedFiling(t *testing.T, db *pgxpool.Pool, repo *string, draftAccount, filingAccount *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	rowExec(t, db, "INSERT INTO refinement_drafts(id,session_id,brief,draft,repo,account_id) VALUES($1,$1,'brief','{}',$2,$3)", id, repo, draftAccount)
	rowExec(t, db, "INSERT INTO refinement_filing_sessions(draft_id,session_id,repo,account_id) VALUES($1,$1,'acme/listed',$2)", id, filingAccount)
	return id
}

type rowFixture struct {
	db                  *pgxpool.Pool
	read                *pgxpool.Conn
	target, other, a, b uuid.UUID
}

func newRowFixture(t *testing.T) rowFixture {
	t.Helper()
	db := pgtest.NewPool(t)
	read, err := db.Acquire(t.Context())
	rowOK(t, err)
	t.Cleanup(read.Release)
	f := rowFixture{db, read, uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	rowExec(t, db, `INSERT INTO accounts(id,account_key) VALUES($1,'a'),($2,'b')`, f.a, f.b)
	rowExec(t, db, `INSERT INTO repositories(id,provider,forge_host,forge_repo_id,display_name)
		VALUES($1,'github','github.com','1','Acme/Listed'),($2,'github','github.com','2','Acme/Other')`, f.target, f.other)
	return f
}

const rowDecisionSQL = `INSERT INTO decision_index(source_sequence,source_entry_hash,run_id,account_id,repo,workflow_id,doctrine_version,decision_class,decided_at,reason_sequence)
	VALUES($1,'hash',$2,$3,$4,'wf','version','class',now(),1)`

func TestRows_Parents(t *testing.T) {
	f := newRowFixture(t)
	run, queue := uuid.New(), uuid.New()
	rowExec(t, f.db, rowRunSQL, run, "local", "7", 7, f.a, f.target)
	rowExec(t, f.db, rowDecisionSQL, 1, run, f.a, "acme/listed")
	rowExec(t, f.db, `INSERT INTO merge_candidate_queue_entries(id,run_id,repo,base_ref,state,anchored_head_sha)
		VALUES($1,$2,'Acme/Listed','main','held','sha')`, queue, run)
	rowExec(t, f.db, `INSERT INTO merge_base_occupancies(run_id,account_id,repo,base_ref,path,head_sha,claimed_at)
		VALUES($1,$2,'ACME/LISTED','main','inline','sha',now())`, run, f.a)
	rowExec(t, f.db, `INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token,run_id)
		VALUES('s','acme/listed','linked',gen_random_uuid(),$1),('s','acme/listed','free',gen_random_uuid(),NULL)`, run)
	rowExec(t, f.db, rowDecisionSQL, 2, run, f.b, "acme/listed")
	rowExec(t, f.db, rowDecisionSQL, 3, run, f.a, "acme/other")
	rowExec(t, f.db, rowDecisionSQL, 4, run, nil, "acme/listed")
	local := uuid.New()
	rowExec(t, f.db, rowRunSQL, local, "local", "7", 7, nil, f.target)
	rowExec(t, f.db, rowDecisionSQL, 5, local, f.a, "acme/listed")
	rowExec(t, f.db, rowCrewSQL, 1, "acme/listed", run, "", "")
	rowExec(t, f.db, rowCrewSQL, 2, "acme/listed", nil, "issue", "")
	rowExec(t, f.db, rowCrewSQL, 3, "acme/listed", nil, "", "decision")
	draft := seedFiling(t, f.db, nil, nil, &f.a)
	m := rowInventory(t, f.db)
	pk := rowKey{Table: "runs", ID: run}
	t.Run("boundNonParent", func(t *testing.T) {
		// A bound non-parent with an infinite timestamp must not even be
		// decoded into time.Time. It supplies no parent evidence.
		rowExec(t, f.db, "INSERT INTO campaigns(id,repo,epic_ref,created_at,repository_id) VALUES(gen_random_uuid(),'a/b','issue:1','infinity',$1)", f.target)
		if len(rowInventory(t, f.db)) != len(m) {
			t.Fatal("bound campaign inventoried")
		}
	})
	t.Run("boundParent", func(t *testing.T) {
		if _, ok := m[pk]; ok {
			t.Fatal("bound parent inventoried")
		}
	})
	for _, tc := range []struct {
		name string
		k    rowKey
	}{
		{"decision", rowKey{Table: "decision_index", Sequence: 1}},
		{"queue", rowKey{Table: "merge_candidate_queue_entries", ID: queue}},
		{"occupancy", rowKey{Table: "merge_base_occupancies", ID: run}},
		{"alertWithRun", rowKey{Table: "alert_incidents", Incident: [3]string{"s", "acme/listed", "linked"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := m[tc.k]
			if o.Parent == nil || o.Parent.Key != pk || !reflect.DeepEqual(o.Parent.RepositoryID, &f.target) {
				t.Fatal("wrong run parent")
			}
			checkHints(t, o, "github", "7", "", &f.a)
		})
	}
	t.Run("alertWithoutRun", func(t *testing.T) {
		o := m[rowKey{Table: "alert_incidents", Incident: [3]string{"s", "acme/listed", "free"}}]
		if o.Parent != nil {
			t.Fatal("invented run link")
		}
		checkHints(t, o, "", "", "", nil)
	})
	t.Run("draftNoRepo", func(t *testing.T) {
		o := m[rowKey{Table: "refinement_filing_sessions", ID: draft}]
		if o.Parent == nil || o.Parent.Key.ID != draft || o.Parent.Repo != nil {
			t.Fatal("lost draft")
		}
		checkHints(t, o, "", "", "", &f.a)
	})
	for _, tc := range []struct {
		name   string
		seq    int64
		reason string
	}{
		{"partition", 2, "parent account mismatch"}, {"repo", 3, "parent repository mismatch"}, {"nullPartition", 4, "parent account mismatch"}, {"nullRunPartition", 5, "parent account mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkHints(t, m[rowKey{Table: "decision_index", Sequence: tc.seq}], "", "", tc.reason, nil)
		})
	}
	t.Run("missing", func(t *testing.T) {
		o := m[rowKey{Table: "decision_index", Sequence: 1}]
		o.Parent = nil
		checkHints(t, o, "", "", "missing parent", nil)
	})
	t.Run("wrongLink", func(t *testing.T) {
		o := m[rowKey{Table: "decision_index", Sequence: 1}]
		o.RunID = new(uuid.New())
		checkHints(t, o, "", "", "missing parent", nil)
	})
	t.Run("noRunName", func(t *testing.T) {
		o := m[rowKey{Table: "decision_index", Sequence: 1}]
		p := *o.Parent
		p.Repo = nil
		o.Parent = &p
		checkHints(t, o, "", "", "parent repository mismatch", nil)
	})
	t.Run("fold", func(t *testing.T) {
		o := m[rowKey{Table: "decision_index", Sequence: 1}]
		o.Repo = new("acme/liſted")
		checkHints(t, o, "", "", "parent repository mismatch", nil)
	})
	t.Run("invalidParent", func(t *testing.T) {
		o := m[rowKey{Table: "decision_index", Sequence: 1}]
		p := *o.Parent
		p.Ref = new("07")
		o.Parent = &p
		checkHints(t, o, "", "", "noncanonical installation ref", nil)
	})
	t.Run("crewMixed", func(t *testing.T) {
		for seq := int64(1); seq <= 3; seq++ {
			checkHints(t, m[rowKey{Table: "crew_messages", Sequence: seq}], "", "", "mixed crew anchors", nil)
		}
	})
}

// Deliberately commit even an application refusal and read from a different
// connection. Rollback at the store boundary must not mask a broad UPDATE.
func (f rowFixture) apply(t *testing.T, o observation) error {
	t.Helper()
	tx, err := f.db.Begin(t.Context())
	rowOK(t, err)
	defer tx.Rollback(t.Context())
	_, bindErr := bindRow(t.Context(), tx, o, f.target, nil)
	rowOK(t, tx.Commit(t.Context()))
	return bindErr
}

func (f rowFixture) check(t *testing.T, want *uuid.UUID, sql string, args ...any) {
	t.Helper()
	var got *uuid.UUID
	rowOK(t, f.read.QueryRow(t.Context(), sql, args...).Scan(&got))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("wrong stored binding (got %v, want %v)", got, want)
	}
}

func changedRow(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, errRowChanged) {
		t.Fatalf("expected drift, got %v", err)
	}
}

func TestStore_ApplyBindsOnlyObservedRows(t *testing.T) {
	const readRun = "SELECT repository_id FROM runs WHERE id=$1"
	t.Run("collation", func(t *testing.T) {
		f := newRowFixture(t)
		// Force text equality without the explicit bytewise operand to
		// accept a case-only change.
		rowExec(t, f.db, `CREATE COLLATION insensitive (provider=icu,locale='und-u-ks-level2',deterministic=false);
			ALTER TABLE repo_acl_entries ALTER COLUMN repo TYPE text COLLATE insensitive`)
		id := uuid.New()
		rowExec(t, f.db, "INSERT INTO repo_acl_entries(id,provider,subject,repo,permission) VALUES($1,'github','user','a/b','read')", id)
		o := rowInventory(t, f.db)[rowKey{Table: "repo_acl_entries", ID: id}]
		rowOK(t, f.read.QueryRow(t.Context(), "UPDATE repo_acl_entries SET repo='A/B' WHERE id=$1 RETURNING xmin::text", id).Scan(&o.Version))
		err := f.apply(t, o)
		f.check(t, nil, "SELECT repository_id FROM repo_acl_entries WHERE id=$1", id)
		changedRow(t, err)
	})
	t.Run("lateTwin", func(t *testing.T) {
		f := newRowFixture(t)
		id, twin, mixed, late := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		rowExec(t, f.db, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source)
			VALUES($1,'Acme/Listed','wf','sha','cli'),($2,'Acme/Listed','wf','sha','cli'),($3,'acme/listed','wf','sha','cli')`, id, twin, mixed)
		o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
		rowExec(t, f.db, rowRunSQL, late, "local", nil, nil, nil, nil)
		err := f.apply(t, o)
		f.check(t, &f.target, readRun, id)
		for _, k := range []uuid.UUID{twin, mixed, late} {
			f.check(t, nil, readRun, k)
		}
		rowOK(t, err)
	})
	for _, tc := range []struct{ name, edit string }{
		{"rawCase", "repo='acme/listed'"}, {"prebound", "repository_id=(SELECT id FROM repositories WHERE forge_repo_id='2')"},
		{"ownAccount", "account_id=(SELECT id FROM accounts WHERE account_key='b')"}, {"nullTransition", "account_id=NULL"},
		{"kind", "runner_kind='github_actions'"}, {"ref", "installation_ref=''"}, {"bigint", "installation_id=7"},
		{"time", "created_at=created_at+interval '1 microsecond'"}, {"version", "state='running'"},
		{"replace", ""}, {"disappeared", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowFixture(t)
			id := uuid.New()
			seed := func() { rowExec(t, f.db, rowRunSQL, id, "local", nil, nil, f.a, nil) }
			seed()
			o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
			switch tc.name {
			case "replace", "disappeared":
				rowExec(t, f.db, "DELETE FROM runs WHERE id=$1", id)
				if tc.name == "replace" {
					seed()
				}
			default:
				rowExec(t, f.db, "UPDATE runs SET "+tc.edit+" WHERE id=$1", id)
				// Isolate each fact by supplying the current version.
				if tc.name != "version" {
					rowOK(t, f.read.QueryRow(t.Context(), "SELECT xmin::text FROM runs WHERE id=$1", id).Scan(&o.Version))
				}
			}
			err := f.apply(t, o)
			switch tc.name {
			case "disappeared":
				var n int
				rowOK(t, f.read.QueryRow(t.Context(), "SELECT count(*) FROM runs WHERE id=$1", id).Scan(&n))
				if n != 0 {
					t.Fatal("recreated vanished row")
				}
			case "prebound":
				f.check(t, &f.other, readRun, id)
			default:
				f.check(t, nil, readRun, id)
			}
			changedRow(t, err)
		})
	}
	t.Run("provider", func(t *testing.T) {
		f := newRowFixture(t)
		id := uuid.New()
		rowExec(t, f.db, "INSERT INTO repo_acl_entries(id,provider,subject,repo,permission) VALUES($1,'github','user','a/b','read')", id)
		o := rowInventory(t, f.db)[rowKey{Table: "repo_acl_entries", ID: id}]
		rowOK(t, f.read.QueryRow(t.Context(), "UPDATE repo_acl_entries SET provider='gitlab' WHERE id=$1 RETURNING xmin::text", id).Scan(&o.Version))
		err := f.apply(t, o)
		f.check(t, nil, "SELECT repository_id FROM repo_acl_entries WHERE id=$1", id)
		changedRow(t, err)
	})
	for _, tc := range []struct{ name, edit string }{
		{"anchor", "issue_ref='issue'"}, {"decisionAnchor", "decision_record_id='record'"}, {"runAnchor", "run_id=(SELECT id FROM runs)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowFixture(t)
			rowExec(t, f.db, rowRunSQL, uuid.New(), "local", nil, nil, nil, nil)
			rowExec(t, f.db, rowCrewSQL, 1, "a/b", nil, "", "")
			o := rowInventory(t, f.db)[rowKey{Table: "crew_messages", Sequence: 1}]
			rowOK(t, f.read.QueryRow(t.Context(), "UPDATE crew_messages SET "+tc.edit+" RETURNING xmin::text").Scan(&o.Version))
			err := f.apply(t, o)
			f.check(t, nil, "SELECT repository_id FROM crew_messages WHERE sent_sequence=1")
			changedRow(t, err)
		})
	}
}

func TestStore_ApplyChildRequiresParentBinding(t *testing.T) {
	const childRead = "SELECT repository_id FROM decision_index WHERE source_sequence=1"
	for _, tc := range []struct{ name, edit string }{
		{"missing", ""}, {"unresolved", ""}, {"otherUUID", ""}, {"changedLink", ""},
		{"changedRaw", "repo='acme/listed'"}, {"changedAccount", "account_id=(SELECT id FROM accounts WHERE account_key='b')"},
		{"changedRef", "installation_ref=NULL"}, {"changedKind", "runner_kind='github_actions'"}, {"changedBigint", "installation_id=NULL"},
		{"changedTime", "created_at=created_at+interval '1 microsecond'"}, {"changedVersion", "state='running'"},
		{"changedBinding", "repository_id=(SELECT id FROM repositories WHERE forge_repo_id='2')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowFixture(t)
			id := uuid.New()
			parentID := &f.target
			switch tc.name {
			case "unresolved":
				parentID = nil
			case "otherUUID":
				parentID = &f.other
			}
			rowExec(t, f.db, rowRunSQL, id, "local", "7", 7, f.a, parentID)
			rowExec(t, f.db, rowDecisionSQL, 1, id, f.a, "acme/listed")
			o := rowInventory(t, f.db)[rowKey{Table: "decision_index", Sequence: 1}]
			switch tc.name {
			case "missing":
				// A real run deletion cascades. Exercise a missing observation
				// with a valid, writable child instead.
				o.Parent = nil
			case "unresolved", "otherUUID":
			case "changedLink":
				twin := uuid.New()
				rowExec(t, f.db, rowRunSQL, twin, "local", "7", 7, f.a, f.target)
				rowOK(t, f.read.QueryRow(t.Context(), "UPDATE decision_index SET run_id=$1 RETURNING xmin::text", twin).Scan(&o.Version))
			default:
				rowExec(t, f.db, "UPDATE runs SET "+tc.edit+" WHERE id=$1", id)
				if tc.name != "changedVersion" {
					rowOK(t, f.read.QueryRow(t.Context(), "SELECT xmin::text FROM runs WHERE id=$1", id).Scan(&o.Parent.Version))
				}
				if tc.name == "changedBinding" {
					parentID = &f.other
				}
			}
			err := f.apply(t, o)
			f.check(t, nil, childRead)
			f.check(t, parentID, "SELECT repository_id FROM runs WHERE id=$1", id)
			changedRow(t, err)
		})
	}
	for _, tc := range []struct {
		name     string
		repo     *string
		conflict bool
	}{
		{"draftConflict", nil, true}, {"draftRepo", new("other/repo"), true},
		{"draftUnbound", nil, false}, {"draftSame", new("Acme/Listed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowFixture(t)
			account := &f.a
			if tc.name == "draftConflict" {
				account = &f.b
			}
			id := seedFiling(t, f.db, tc.repo, account, &f.a)
			o := rowInventory(t, f.db)[rowKey{Table: "refinement_filing_sessions", ID: id}]
			err := f.apply(t, o)
			const filingRead = "SELECT repository_id FROM refinement_filing_sessions WHERE draft_id=$1"
			f.check(t, nil, "SELECT repository_id FROM refinement_drafts WHERE id=$1", id)
			if tc.conflict {
				f.check(t, nil, filingRead, id)
				changedRow(t, err)
			} else {
				f.check(t, &f.target, filingRead, id)
				rowOK(t, err)
			}
		})
	}
	for _, mode := range []string{"inBatch", "locked"} {
		t.Run(mode, func(t *testing.T) {
			f := newRowFixture(t)
			id := uuid.New()
			var bound *uuid.UUID
			if mode == "locked" {
				bound = &f.target
			}
			rowExec(t, f.db, rowRunSQL, id, "local", "7", 7, f.a, bound)
			rowExec(t, f.db, rowDecisionSQL, 1, id, f.a, "acme/listed")
			rows := rowInventory(t, f.db)
			child := rows[rowKey{Table: "decision_index", Sequence: 1}]
			tx, err := f.db.Begin(t.Context())
			rowOK(t, err)
			defer tx.Rollback(t.Context())
			applied := make(map[rowKey]rowBinding)
			if mode == "inBatch" {
				k := rowKey{Table: "runs", ID: id}
				b, err := bindRow(t.Context(), tx, rows[k], f.target, nil)
				rowOK(t, err)
				applied[k] = b
			}
			_, err = bindRow(t.Context(), tx, child, f.target, applied)
			rowOK(t, err)
			const lock = "SELECT id FROM runs WHERE id=$1 FOR UPDATE NOWAIT"
			_, err = f.read.Exec(t.Context(), lock, id)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Errorf("parent not locked: %v", err)
			}
			rowOK(t, tx.Commit(t.Context()))
			_, err = f.read.Exec(t.Context(), lock, id)
			rowOK(t, err)
			f.check(t, &f.target, childRead)
			f.check(t, &f.target, "SELECT repository_id FROM runs WHERE id=$1", id)
		})
	}
}

func TestStore_ApplyAlertIncidentTupleKeys(t *testing.T) {
	f := newRowFixture(t)
	keys := [][3]string{
		{"s", "acme/listed", "acme/listed/x"},
		{"s/acme/listed", "acme/listed", "x"},
		{"other", "acme/listed", "acme/listed/x"},
		{"s", "acme/listed", "other"},
		{"s", "acme/other", "acme/listed/x"},
	}
	// All share xmin and first_seen_at. Only a tuple distinguishes them.
	tx, err := f.db.Begin(t.Context())
	rowOK(t, err)
	defer tx.Rollback(t.Context())
	for _, k := range keys {
		_, err := tx.Exec(t.Context(), "INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token) VALUES($1,$2,$3,gen_random_uuid())", k[0], k[1], k[2])
		rowOK(t, err)
	}
	rowOK(t, tx.Commit(t.Context()))
	rows := rowInventory(t, f.db)
	if len(rows) != len(keys) {
		t.Fatalf("inventory count %d", len(rows))
	}
	first := rows[rowKey{Table: "alert_incidents", Incident: keys[0]}]
	second := rows[rowKey{Table: "alert_incidents", Incident: keys[1]}]
	if first.Key.String() == second.Key.String() {
		t.Fatal("incident tuple collision")
	}
	if first.Key.String() != `["s","acme/listed","acme/listed/x"]` ||
		(rowKey{Table: "decision_index", Sequence: 77}).String() != `[77]` ||
		(rowKey{Table: "runs", ID: f.a}).String() != `["`+f.a.String()+`"]` {
		t.Fatal("wrong typed JSON tuple")
	}
	const read = "SELECT repository_id FROM alert_incidents WHERE source_id=$1 AND repo=$2 AND fingerprint=$3"
	t.Run("repoKey", func(t *testing.T) {
		// Pin the typed key independently from the redundant raw text.
		stale := first
		stale.Key.Incident[1] = keys[4][1]
		err := f.apply(t, stale)
		for _, k := range keys {
			f.check(t, nil, read, k[0], k[1], k[2])
		}
		changedRow(t, err)
	})
	t.Run("target", func(t *testing.T) {
		err := f.apply(t, first)
		for i, k := range keys {
			var want *uuid.UUID
			if i == 0 {
				want = &f.target
			}
			f.check(t, want, read, k[0], k[1], k[2])
		}
		rowOK(t, err)
	})
}

func TestRows_Returning(t *testing.T) {
	t.Run("multiple", func(t *testing.T) {
		// Simulate a broken key on a transaction-local copy. The two rows
		// match all predicates, including version. A single-row scan would
		// silently take the first result.
		f := newRowFixture(t)
		id := uuid.New()
		rowExec(t, f.db, rowRunSQL, id, "local", nil, nil, nil, nil)
		o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
		tx, err := f.db.Begin(t.Context())
		rowOK(t, err)
		defer tx.Rollback(t.Context())
		_, err = tx.Exec(t.Context(), "CREATE TEMP TABLE runs ON COMMIT DROP AS SELECT * FROM public.runs UNION ALL SELECT * FROM public.runs")
		rowOK(t, err)
		rowOK(t, tx.QueryRow(t.Context(), "SELECT xmin::text FROM runs LIMIT 1").Scan(&o.Version))
		_, err = bindRow(t.Context(), tx, o, f.target, nil)
		changedRow(t, err)
		rowOK(t, tx.Rollback(t.Context()))
		f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", id)
	})
	for _, tc := range []struct{ name, body string }{
		{"key", "NEW.id := gen_random_uuid(); RETURN NEW;"},
		{"binding", "NEW.repository_id := NULL; RETURN NEW;"},
		{"zero", "RETURN NULL;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRowFixture(t)
			id := uuid.New()
			rowExec(t, f.db, rowRunSQL, id, "local", nil, nil, nil, nil)
			o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
			rowExec(t, f.db, `CREATE FUNCTION alter_result() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+tc.body+` END $$;
				CREATE TRIGGER alter_result BEFORE UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION alter_result()`)
			tx, err := f.db.Begin(t.Context())
			rowOK(t, err)
			defer tx.Rollback(t.Context())
			_, err = bindRow(t.Context(), tx, o, f.target, nil)
			if err == nil {
				rowOK(t, tx.Commit(t.Context()))
			} else {
				rowOK(t, tx.Rollback(t.Context()))
			}
			f.check(t, nil, "SELECT repository_id FROM runs")
			changedRow(t, err)
		})
	}
}

func TestRows_SQLFailure(t *testing.T) {
	t.Run("scan", func(t *testing.T) {
		f := newRowFixture(t)
		rowExec(t, f.db, rowRunSQL, uuid.New(), "local", nil, nil, nil, nil)
		rowExec(t, f.db, "INSERT INTO campaigns(id,repo,epic_ref,created_at) VALUES(gen_random_uuid(),'a/b','issue:1','infinity')")
		tx, err := f.db.Begin(t.Context())
		rowOK(t, err)
		defer tx.Rollback(t.Context())
		rows, err := scanRows(t.Context(), tx)
		if rows != nil || err == nil || !strings.Contains(err.Error(), "inventory campaigns:") {
			t.Fatalf("lost scan failure %v", err)
		}
	})
	t.Run("prepare", func(t *testing.T) {
		f := newRowFixture(t)
		id := uuid.New()
		rowExec(t, f.db, rowRunSQL, id, "local", nil, nil, nil, nil)
		o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
		tx, err := f.db.Begin(t.Context())
		rowOK(t, err)
		defer tx.Rollback(t.Context())
		_, err = tx.Exec(t.Context(), "ALTER TABLE runs RENAME COLUMN installation_ref TO removed")
		rowOK(t, err)
		_, err = bindRow(t.Context(), tx, o, f.target, nil)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42703" {
			t.Fatalf("lost prepare failure %v", err)
		}
		rowOK(t, tx.Rollback(t.Context()))
		f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", id)
	})
	t.Run("inventory", func(t *testing.T) {
		f := newRowFixture(t)
		rowExec(t, f.db, rowRunSQL, uuid.New(), "local", nil, nil, nil, nil)
		rowExec(t, f.db, "ALTER TABLE merge_queue_external_advances DROP COLUMN repository_id")
		tx, err := f.db.Begin(t.Context())
		rowOK(t, err)
		defer tx.Rollback(t.Context())
		rows, err := scanRows(t.Context(), tx)
		var pgErr *pgconn.PgError
		if rows != nil || !errors.As(err, &pgErr) || pgErr.Code != "42703" {
			t.Fatalf("partial inventory %v err=%v", rows, err)
		}
	})
	t.Run("bind", func(t *testing.T) {
		f := newRowFixture(t)
		id := uuid.New()
		rowExec(t, f.db, rowRunSQL, id, "local", nil, nil, nil, nil)
		o := rowInventory(t, f.db)[rowKey{Table: "runs", ID: id}]
		tx, err := f.db.Begin(t.Context())
		rowOK(t, err)
		defer tx.Rollback(t.Context())
		_, err = bindRow(t.Context(), tx, o, uuid.New(), nil)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("lost FK error %v", err)
		}
		rowOK(t, tx.Rollback(t.Context()))
		f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", id)
	})
}
