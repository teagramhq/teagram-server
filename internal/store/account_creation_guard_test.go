package store_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestAccountCreationPathsStayBehindAdmission keeps the username account
// creation sequence in one production function. The other allowed primitive
// calls are phone-account fixtures, authentication, username-management paths,
// the metadata-aware key-binding wrapper, and the root-only password-bearing
// operator path; adding a new call site requires naming it here.
func TestAccountCreationPathsStayBehindAdmission(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var violations []string
	seenAdmissionCalls := map[string]bool{}
	allowed := map[string]map[string]map[string]bool{
		"internal/api/auth.go": {
			"handleSignInPhone": {"BindAuthKeyUser": true},
		},
		"internal/store/admission.go": {
			"AdmitUsernameWithInvitePolicy": {
				"CreateUsernameUser":          true,
				"ClaimUsername":               true,
				"BindAuthKeyUserWithMetadata": true,
			},
		},
		// The SQLite adapter forwards these same query primitives for Store; the
		// production call sites remain covered by the allowlist below.
		"internal/store/sqlite_adapter_gen.go": {
			"ClaimUsername":               {"ClaimUsername": true},
			"CreateUsernameUser":          {"CreateUsernameUser": true},
			"BindAuthKeyUser":             {"BindAuthKeyUser": true},
			"BindAuthKeyUserWithMetadata": {"BindAuthKeyUserWithMetadata": true},
		},
		"internal/store/authkeys.go": {
			"BindAuthKeyUser":             {"BindAuthKeyUser": true},
			"BindAuthKeyUserWithMetadata": {"BindAuthKeyUserWithMetadata": true},
		},
		// These Store methods are test fixtures, root-only local provisioning, or
		// account/channel username management, not unauthenticated RPC issuance.
		"internal/store/users.go": {
			"CreateUser":                        {"CreateUser": true},
			"CreateUsernameUser":                {"CreateUsernameUser": true},
			"CreateUsernameAccountWithPassword": {"CreateUsernameUser": true, "ClaimUsername": true},
			"UpdateUsername":                    {"ClaimUsername": true},
			"updateUsername":                    {"ClaimUsername": true},
			"ClaimUsername":                     {"ClaimUsername": true},
			"ClaimChannelUsername":              {"ClaimUsername": true},
		},
		// Operator provisioning is local and password-bearing; bot creation is
		// likewise restricted to the root-only teagramd operator command.
		"internal/store/bot_accounts.go": {
			"CreateBot": {"ClaimUsername": true},
		},
		"internal/store/channels.go": {
			"EditChannelUsername": {"ClaimUsername": true},
		},
	}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "bin", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			function := fn.Name.Name
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				name := selector.Sel.Name
				if !trackedPrimitive(name) {
					return true
				}
				if rel == "internal/store/admission.go" && function == "AdmitUsernameWithInvitePolicy" {
					seenAdmissionCalls[name] = true
				}
				if !allowedCall(allowed, rel, function, name) {
					violations = append(violations, fmt.Sprintf(
						"%s:%d %s in %s is outside the allowlist",
						rel, fset.Position(call.Pos()).Line, name, function,
					))
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk source tree: %v", err)
	}
	for _, name := range []string{"CreateUsernameUser", "ClaimUsername", "BindAuthKeyUserWithMetadata"} {
		if !seenAdmissionCalls[name] {
			violations = append(violations, "admission.go:AdmitUsernameWithInvitePolicy does not call "+name)
		}
	}
	if len(violations) != 0 {
		sort.Strings(violations)
		t.Fatalf("account-creation path escaped the admission boundary:\n\t%s", strings.Join(violations, "\n\t"))
	}
}

func trackedPrimitive(name string) bool {
	switch name {
	case "CreateUsernameUser", "ClaimUsername", "BindAuthKeyUser", "BindAuthKeyUserWithMetadata", "CreateUser":
		return true
	default:
		return false
	}
}

func allowedCall(allowed map[string]map[string]map[string]bool, file, function, primitive string) bool {
	return allowed[file][function][primitive]
}
