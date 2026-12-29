package admin

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// auditReasonCatalog is every reason code the handlers write to the audit
// log — the "reason" field of a LogFailure detail — sorted, as the scan
// reads it. It is the union over two builds: this package on its own, and
// the same package with the commercial overlay copied in (the overlay's
// guardrail.go replaces the community one, so each build has codes the other
// lacks). The console's audit center labels each code in four languages
// (Enterprise_Front_End src/locales/*.ts, audit.reason; the list it checks
// against is generated from this one, src/utils/backend-reasons.ts). A code
// that is not listed shows there as raw text.
//
// TestAuditReasonCatalog reads the sources of this package and of ../mcp
// (which writes audit failures too). A new reason code fails the test until
// it is listed: add its four labels to the locales, regenerate the console's
// list, then paste the catalog the failure prints — in both builds, keeping
// the union.

var auditReasonCatalog = []string{
	"access_denied",
	"account_key_duplicate",
	"account_name_exists",
	"account_not_found",
	"action_not_found",
	"action_not_pending",
	"activation_failed",
	"add_org_member_failed",
	"add_team_member_failed",
	"admin_core_permission",
	"admin_core_permission_remove",
	"admin_required",
	"alert_not_found",
	"alert_rule_exists",
	"already_processed",
	"application_in_use",
	"application_name_exists",
	"application_not_found",
	"application_unavailable",
	"apply_action_failed",
	"apply_failed",
	"auth_degraded",
	"bind_failed",
	"budget_application_failed",
	"budget_calibration_failed",
	"budget_negative",
	"budget_period_invalid",
	"budget_target_mutual",
	"budget_target_required",
	"builtin_fingerprint",
	"cache_ttl_range",
	"calibration_failed",
	"calibration_in_progress",
	"cannot_delete_last_admin",
	"cannot_delete_self",
	"cannot_demote_last_admin",
	"cannot_disable_last_admin",
	"cannot_remove_last_org_admin",
	"cannot_remove_last_team_admin",
	"capability_in_use",
	"capability_member_is_alias",
	"capability_member_modality",
	"check_admin_count_failed",
	"check_alert_rule_failed",
	"check_member_modality_failed",
	"check_member_name_failed",
	"check_org_membership_failed",
	"check_references_failed",
	"check_rule_failed",
	"check_team_membership_failed",
	"circuit_breaker_duration",
	"circuit_breaker_max_duration_range",
	"circuit_breaker_threshold",
	"circuit_probe_enabled_invalid",
	"circuit_probe_interval_range",
	"clear_pending_actions_failed",
	"code_exchange_failed",
	"config_changed",
	"conflict",
	"cooldown_range",
	"copy_failed",
	"cors_origin_excluded",
	"cost_center_name_exists",
	"cost_center_not_found",
	"cost_center_unavailable",
	"count_reports_failed",
	"create_alert_failed",
	"create_budget_request_failed",
	"create_compliance_policy_failed",
	"create_failed",
	"create_organization_failed",
	"create_role_failed",
	"create_team_failed",
	"cron_required",
	"currency_invalid",
	"currency_locked",
	"currency_required",
	"cursor_failed",
	"days_cap_exceeded",
	"delete_alert_failed",
	"delete_failed",
	"delete_members_failed",
	"delete_organization_failed",
	"delete_role_failed",
	"delete_team_failed",
	"delivery_not_recorded",
	"denied",
	"disable_team_keys_failed",
	"dismiss_action_failed",
	"duplicate_failed",
	"duplicate_fingerprint",
	"duplicate_model",
	"duplicate_name",
	"embeddings_ttl_range",
	"empty_license",
	"empty_payload",
	"encrypt_failed",
	"encryption_key_generation_removed",
	"failed_read_file",
	"filing_mismatch",
	"fingerprint_candidate_failed",
	"fingerprint_mismatch",
	"forbidden",
	"generate_insight_failed",
	"get_failed",
	"get_user_failed",
	"grace_hours_negative",
	"hash_failed",
	"hash_password_failed",
	"health_probe_enabled_invalid",
	"health_probe_interval_range",
	"health_tracker_unavailable",
	"ids_required",
	"idtoken_invalid",
	"incorrect_old_password",
	"insufficient_permissions",
	"internal_error",
	"invalid_action",
	"invalid_base_url",
	"invalid_channels",
	"invalid_config",
	"invalid_credentials",
	"invalid_direction",
	"invalid_display_name",
	"invalid_email",
	"invalid_engine_error_action",
	"invalid_event_types",
	"invalid_guardrail_type",
	"invalid_id",
	"invalid_ip_binding",
	"invalid_license",
	"invalid_modality",
	"invalid_module",
	"invalid_name",
	"invalid_oversize_action",
	"invalid_password",
	"invalid_regex",
	"invalid_request",
	"invalid_review_action",
	"invalid_role_id",
	"invalid_role_name",
	"invalid_routing_strategy",
	"invalid_scope",
	"invalid_seq",
	"invalid_severity",
	"invalid_status",
	"invalid_status_transition",
	"invalid_stream_mode",
	"invalid_target_format",
	"invalid_target_team",
	"invalid_template",
	"invalid_time_windows",
	"invalid_timezone",
	"invalid_transition",
	"invalid_value",
	"key_generation_failed",
	"key_not_found",
	"key_request_claim_expired",
	"key_request_not_approved",
	"key_service_unavailable",
	"license_expired",
	"license_key_required",
	"license_required",
	"license_server_not_configured",
	"list_members_failed",
	"load_compliance_policy_failed",
	"marshal_failed",
	"model_extension_invalid",
	"model_immutable_fields",
	"model_mapping_exists",
	"model_name_required",
	"no_file_uploaded",
	"non_positive_setting",
	"not_configured",
	"not_found",
	"not_suspended",
	"old_password_required",
	"org_context_required",
	"org_disabled",
	"org_has_active_resources",
	"org_member_exists",
	"org_name_invalid",
	"org_name_taken",
	"org_not_found",
	"org_scope_mismatch",
	"own_team_keys_only",
	"own_team_only",
	"owner_lookup_failed",
	"owner_unavailable",
	"password_mismatch",
	"password_not_set",
	"password_too_long",
	"password_too_short",
	"password_unchanged",
	"permission_denied",
	"persist_failed",
	"plan_pool_unavailable",
	"prices_negative",
	"profile_bound",
	"project_in_use",
	"project_name_exists",
	"project_not_found",
	"project_unavailable",
	"provider_api_version_invalid",
	"provider_exists",
	"provider_has_models",
	"provider_managed",
	"provider_not_found",
	"provider_url_invalid",
	"publish_failed",
	"query_failed",
	"quota_config_invalid",
	"rate_limited",
	"reassign_and_delete_role_failed",
	"reauth_unavailable",
	"referenced_rule_not_found",
	"refresh_failed",
	"reload_permission_cache_failed",
	"remove_org_member_failed",
	"remove_team_member_failed",
	"render_failed",
	"replay_failed",
	"replay_invalid_body",
	"replay_path_not_allowed",
	"replay_truncated",
	"report_limit_reached",
	"report_name_empty",
	"report_not_found",
	"request_already_processed",
	"request_creation_failed",
	"request_not_found",
	"request_not_pending",
	"retry_budget_range",
	"revoke_failed",
	"role_has_users",
	"role_name_duplicate",
	"role_not_found",
	"rotate_failed",
	"routing_fields_invalid",
	"row_cap_exceeded",
	"row_cap_reached",
	"rule_id_required",
	"rule_not_found",
	"save_actions_failed",
	"save_failed",
	"scan_failed",
	"schedule_not_found",
	"scope_exceeded",
	"secret_resolve_failed",
	"self_approval",
	"stale_candidate",
	"state_invalid",
	"stream_failed",
	"sync_failed",
	"system_role_delete",
	"target_not_found",
	"target_type_invalid",
	"target_user_disabled",
	"team_member_exists",
	"team_name_exists",
	"team_not_found",
	"terminal_state",
	"test_failed",
	"threshold_range",
	"timezone_locked", // setup.go: the statistics time zone is set once, at first-time setup
	"token_generation_failed",
	"token_mint_failed",
	"tolerance_feedback_failed",
	"transfer_target_required",
	"transition_failed",
	"unauthorized",
	"unknown_config_key",
	"unknown_preference_key",
	"update_compliance_policy_failed",
	"update_failed",
	"update_org_member_role_failed",
	"update_organization_failed",
	"update_role_failed",
	"update_role_permissions_failed",
	"update_team_failed",
	"upstream_header_forbidden",
	"upstream_header_invalid",
	"url_rejected",
	"url_required",
	"user_already_in_org",
	"user_already_in_team",
	"user_exists",
	"user_not_found",
	"user_provision_failed",
	"version_conflict",
	"webhook_url_internal",
	"webhook_url_invalid",
	"window_cap_exceeded",
	"window_stale",
	"write_once_conflict",
	"write_once_delete",
	"wrong_current_password",
	"wrong_old_password",
}

// auditReasonByHand lists the codes of the sites the scan cannot read
// (auditReasonUnreadable). They are checked like the scanned ones, so the
// catalog the failure prints can be pasted over auditReasonCatalog without
// losing them.
var auditReasonByHand = []string{
	"cron_invalid",        // datalens_schedule.go (commercial overlay): scheduleTimingError's reason
	"cursor_failed",       // usage_billing_lines.go (commercial overlay): the billing-lines export's cursor
	"no_active_account",   // provider_accounts.go: resolvePoolCredential's reason
	"query_failed",        // usage_billing_lines.go (commercial overlay): the billing-lines export's query
	"row_cap_exceeded",    // usage_billing_lines.go (commercial overlay): more lines than one export writes
	"scan_failed",         // usage_billing_lines.go (commercial overlay): a row the export could not read
	"timezone_invalid",    // datalens_schedule.go (commercial overlay): scheduleTimingError's reason
	"window_cap_exceeded", // usage_billing_lines.go (commercial overlay): wider than the export takes
}

// auditReasonFreeText lists the reasons written as a sentence rather than a
// code. The audit center shows them as they are.
var auditReasonFreeText = []string{
	"approver must differ from requester",
	"duplicate api_key",
	"invalid id",
	"not found",
	"not pending_promotion",
	"policy_id required",
	"source_id required",
	"unexpected status",
}

// auditReasonDirs are the packages whose handlers write audit failures.
var auditReasonDirs = []string{".", "../mcp"}

// auditReasonUnreadable acknowledges, per file, how many reasons the scan
// cannot read: one that arrives as a call result or is built branch by
// branch. Their codes are in auditReasonByHand. A new unreadable reason
// fails the test until it is looked at.
var auditReasonUnreadable = map[string]int{
	"datalens_schedule.go": 2,  // scheduleTimingError's reason: cron_invalid or timezone_invalid
	"keys.go":              2,  // internal_error, or the code filingRejection reads off the error
	"keys_filing_batch.go": 1,  // the commercial overlay's refused() closure: the same filing code read off the error, or internal_error
	"provider_accounts.go": 2,  // resolvePoolCredential's reason
	"rag_admin.go":         11, // err.Error() and validation messages are written as the reason
	// The commercial overlay's fail() closure of the billing-lines CSV export: one of the five
	// codes listed in auditReasonByHand.
	"usage_billing_lines.go": 1,
}

var auditReasonCodeShape = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

func TestAuditReasonCatalog(t *testing.T) {
	used, unreadable := scanAuditReasons(t, auditReasonScanDirs(t))
	catalog := slices.Concat(auditReasonCatalog, auditReasonByHand)

	var missing []string
	for code, pos := range used {
		if auditReasonCodeShape.MatchString(code) {
			if !slices.Contains(catalog, code) {
				missing = append(missing, code)
			}
			continue
		}
		if !slices.Contains(auditReasonFreeText, code) {
			t.Errorf("audit reason %q (%s) is neither a code nor in auditReasonFreeText", code, pos)
		}
	}
	sort.Strings(missing)
	for _, code := range missing {
		t.Errorf("audit reason code %q is not in auditReasonCatalog — add its labels to audit.reason in the four locales, then add it here", code)
	}
	if len(missing) > 0 {
		t.Logf("regenerated catalog (%d codes):\n%s", len(used), renderAuditReasonCatalog(used))
	}

	perFile := map[string]int{}
	for _, site := range unreadable {
		perFile[filepath.Base(site.file)]++
	}
	for file, n := range perFile {
		if n > auditReasonUnreadable[file] {
			t.Errorf("%s: %d audit reason(s) the scan cannot read, %d acknowledged in auditReasonUnreadable — first at %s; add the code(s) to auditReasonCatalog by hand and acknowledge the site",
				file, n, auditReasonUnreadable[file], firstSite(unreadable, file))
		}
	}
}

func auditReasonScanDirs(t *testing.T) []string {
	t.Helper()
	var dirs []string
	for _, d := range auditReasonDirs {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		t.Fatal("no source directory to scan")
	}
	return dirs
}

func firstSite(sites []unreadableReason, file string) string {
	for _, s := range sites {
		if filepath.Base(s.file) == file {
			return fmt.Sprintf("%s:%d (%s)", file, s.line, s.what)
		}
	}
	return file
}

func renderAuditReasonCatalog(used map[string]string) string {
	var codes, text []string
	for code := range used {
		if auditReasonCodeShape.MatchString(code) {
			codes = append(codes, code)
		} else {
			text = append(text, code)
		}
	}
	sort.Strings(codes)
	sort.Strings(text)
	var b strings.Builder
	b.WriteString("var auditReasonCatalog = []string{\n")
	for _, c := range codes {
		fmt.Fprintf(&b, "\t%q,\n", c)
	}
	b.WriteString("}\n\nvar auditReasonFreeText = []string{\n")
	for _, c := range text {
		fmt.Fprintf(&b, "\t%q,\n", c)
	}
	b.WriteString("}")
	return b.String()
}

// ---------------------------------------------------------------------------
// The scan
// ---------------------------------------------------------------------------

type unreadableReason struct {
	file string
	line int
	what string
}

// fnCtx is the function or closure a reason is written in. Its parameters
// matter for the wrappers that take the reason and log it (the literal is
// at each call), its local variables for a reason assigned on the way.
type fnCtx struct {
	name    string
	params  []string
	assigns map[string][]ast.Expr
}

func newFnCtx(name string, params *ast.FieldList) *fnCtx {
	fn := &fnCtx{name: name, assigns: map[string][]ast.Expr{}}
	if params != nil {
		for _, f := range params.List {
			for _, n := range f.Names {
				fn.params = append(fn.params, n.Name)
			}
		}
	}
	return fn
}

func (fn *fnCtx) paramIndex(name string) int { return slices.Index(fn.params, name) }

func (fn *fnCtx) isLocal(name string) bool {
	_, assigned := fn.assigns[name]
	return assigned || fn.paramIndex(name) >= 0
}

// reasonForwarder is a wrapper parameter that carries the reason to the log.
type reasonForwarder struct {
	name   string
	index  int
	suffix string
}

type reasonCall struct {
	callee string
	args   []ast.Expr
	fn     *fnCtx
}

type reasonScanner struct {
	fset    *token.FileSet
	consts  map[string]string          // string constants by name
	structs map[string][]string        // struct type -> field names in order
	fields  map[string]map[string]bool // unexported field name -> codes assigned to it
	used    map[string]string          // code -> first position it was read at
	queue   []reasonForwarder
	calls   []reasonCall
	unread  []unreadableReason
}

// scanAuditReasons returns the reason codes the handlers of dirs write, each
// with where it was first read, and the sites that could not be read.
func scanAuditReasons(t *testing.T, dirs []string) (map[string]string, []unreadableReason) {
	t.Helper()
	s := &reasonScanner{
		fset:    token.NewFileSet(),
		consts:  map[string]string{},
		structs: map[string][]string{},
		fields:  map[string]map[string]bool{},
		used:    map[string]string{},
	}
	var files []*ast.File
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(s.fset, filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
	}
	for _, f := range files {
		s.readDeclarations(f)
	}
	for _, f := range files {
		s.readStructReasons(f)
	}
	for _, f := range files {
		s.readBodies(f)
	}
	// What the wrappers were handed: the reason of a wrapper parameter is
	// the literal at each call of the wrapper, which may itself be a
	// wrapper's parameter — so the queue is drained until it stops growing.
	for i := 0; i < len(s.queue) && i < 512; i++ {
		fwd := s.queue[i]
		if slices.Contains(s.queue[:i], fwd) {
			continue
		}
		for _, call := range s.calls {
			if call.callee == fwd.name && fwd.index < len(call.args) {
				s.resolve(call.args[fwd.index], call.fn, fwd.suffix, 0)
			}
		}
	}
	return s.used, s.unread
}

func strLit(e ast.Expr) (string, bool) {
	if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
		v, err := strconv.Unquote(lit.Value)
		return v, err == nil
	}
	return "", false
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

func (s *reasonScanner) readDeclarations(file *ast.File) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				var val ast.Expr
				switch {
				case i < len(vs.Values):
					val = vs.Values[i]
				case len(vs.Values) == 1:
					val = vs.Values[0]
				}
				if v, ok := strLit(val); ok {
					s.consts[n.Name] = v
				}
			}
		}
	}
}

// readStructReasons collects the codes assigned to an unexported field of
// the package's structs, keyed or by position: a reason that reaches the
// log as a field (rejected.code) takes the values the literals give it.
func (s *reasonScanner) readStructReasons(file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		var names []string
		for _, f := range st.Fields.List {
			if len(f.Names) == 0 { // embedded: no field of its own to assign
				names = append(names, "")
				continue
			}
			for _, n := range f.Names {
				names = append(names, n.Name)
			}
		}
		s.structs[ts.Name.Name] = names
		return true
	})
	ast.Inspect(file, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || cl.Type == nil {
			return true
		}
		var typeName string
		switch ty := cl.Type.(type) {
		case *ast.Ident:
			typeName = ty.Name
		case *ast.UnaryExpr:
			if id, ok := ty.X.(*ast.Ident); ok {
				typeName = id.Name
			}
		}
		fields, known := s.structs[typeName]
		if !known || len(cl.Elts) == 0 {
			return true
		}
		if _, keyed := cl.Elts[0].(*ast.KeyValueExpr); keyed {
			for _, elt := range cl.Elts {
				kv := elt.(*ast.KeyValueExpr)
				if id, ok := kv.Key.(*ast.Ident); ok && unexportedName(id.Name) {
					s.fieldCode(id.Name, kv.Value)
				}
			}
			return true
		}
		for i, elt := range cl.Elts {
			if i < len(fields) && fields[i] != "" {
				s.fieldCode(fields[i], elt)
			}
		}
		return true
	})
}

func unexportedName(name string) bool {
	return name != "" && strings.ToUpper(name[:1]) != name[:1]
}

// fieldCode notes a code a struct literal gives to one of its fields.
func (s *reasonScanner) fieldCode(field string, val ast.Expr) {
	code, ok := s.literal(val)
	if !ok {
		return
	}
	if s.fields[field] == nil {
		s.fields[field] = map[string]bool{}
	}
	s.fields[field][code] = true
}

// literal reads a string literal or the value of a string constant.
func (s *reasonScanner) literal(e ast.Expr) (string, bool) {
	if code, ok := strLit(e); ok {
		return code, true
	}
	if id, ok := e.(*ast.Ident); ok {
		code, ok := s.consts[id.Name]
		return code, ok
	}
	return "", false
}

func (s *reasonScanner) readBodies(file *ast.File) {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			s.walk(newFnCtx(fn.Name.Name, fn.Type.Params), fn.Body)
		}
	}
}

// walk reads one function or closure: what its variables are assigned and
// what it calls, then every reason it writes and every closure in it.
func (s *reasonScanner) walk(fn *fnCtx, body *ast.BlockStmt) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if len(v.Lhs) != len(v.Rhs) {
				return true
			}
			for i, lhs := range v.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					fn.assigns[id.Name] = append(fn.assigns[id.Name], v.Rhs[i])
				}
			}
		case *ast.CallExpr:
			if name := calleeName(v.Fun); name != "" {
				s.calls = append(s.calls, reasonCall{name, v.Args, fn})
			}
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.AssignStmt:
			named := false
			for i, lhs := range v.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(v.Rhs) {
					if lit, ok := v.Rhs[i].(*ast.FuncLit); ok {
						// refuse := func(reason string) {...} is called by its variable
						s.walk(newFnCtx(id.Name, lit.Type.Params), lit.Body)
						named = true
					}
				}
			}
			return !named
		case *ast.FuncLit:
			s.walk(newFnCtx("", v.Type.Params), v.Body)
			return false
		case *ast.CompositeLit:
			for _, elt := range v.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := strLit(kv.Key); ok && key == "reason" {
					s.resolve(kv.Value, fn, "", 0)
				}
			}
		}
		return true
	})
}

// resolve reads the reason written by expr inside fn. suffix is appended to
// a reason that comes from a parameter (verb + "_failed").
func (s *reasonScanner) resolve(expr ast.Expr, fn *fnCtx, suffix string, depth int) {
	if depth > 8 {
		s.cannotRead(expr, "assigned in a loop")
		return
	}
	switch v := expr.(type) {
	case *ast.BasicLit:
		if code, ok := strLit(v); ok {
			s.found(code+suffix, v)
		} else {
			s.cannotRead(v, "not a string")
		}
	case *ast.Ident:
		if rhs, assigned := fn.assigns[v.Name]; assigned {
			s.assigned(v.Name, rhs, fn, suffix, depth)
			return
		}
		if code, ok := s.consts[v.Name]; ok {
			s.found(code+suffix, v)
			return
		}
		if i := fn.paramIndex(v.Name); i >= 0 && fn.name != "" {
			s.queue = append(s.queue, reasonForwarder{fn.name, i, suffix})
			return
		}
		s.cannotRead(v, "a variable or parameter it cannot follow")
	case *ast.SelectorExpr:
		if id, ok := v.X.(*ast.Ident); ok && !fn.isLocal(id.Name) {
			if code, ok := s.consts[v.Sel.Name]; ok {
				s.found(code+suffix, v)
				return
			}
		}
		if codes := s.fields[v.Sel.Name]; len(codes) > 0 {
			for code := range codes {
				s.found(code+suffix, v)
			}
			return
		}
		s.cannotRead(v, "a field of another package or a struct without literals")
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			s.cannotRead(v, "an expression")
			return
		}
		if add, ok := strLit(v.Y); ok {
			s.resolve(v.X, fn, add+suffix, depth+1)
			return
		}
		s.cannotRead(v, "a concatenation")
	default:
		s.cannotRead(expr, "a value computed at runtime")
	}
}

// assigned reads a reason held by a local variable: every value it is given
// is a reason the site can write.
func (s *reasonScanner) assigned(name string, rhs []ast.Expr, fn *fnCtx, suffix string, depth int) {
	for _, e := range rhs {
		if id, ok := e.(*ast.Ident); ok && id.Name == name {
			continue
		}
		s.resolve(e, fn, suffix, depth+1)
	}
}

func (s *reasonScanner) found(code string, at ast.Node) {
	if code == "" {
		return
	}
	if _, seen := s.used[code]; !seen {
		s.used[code] = s.fset.Position(at.Pos()).String()
	}
}

func (s *reasonScanner) cannotRead(at ast.Node, what string) {
	pos := s.fset.Position(at.Pos())
	s.unread = append(s.unread, unreadableReason{file: pos.Filename, line: pos.Line, what: what})
}
