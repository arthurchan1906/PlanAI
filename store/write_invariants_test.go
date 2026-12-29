package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestWriteInvariants 把 2026-12-28 Claude/Codex 交叉审核建立的写路径不变量
// 固化成回归检查，避免同类缺陷再次出现：
//
//  1. 非测试代码不得丢弃 execBusy / .Exec / .ExecContext 的返回错误
//     （直接调用语句、_, _ = 赋值、defer、go 均算丢弃）。
//  2. 业务表不得使用 INSERT OR REPLACE：REPLACE 的“先删后插”语义会破坏
//     同步捕获（recursive_triggers=0 时只触发 INSERT）。派生索引 fts5_index
//     是唯一白名单。
//  3. 删除 commits 必须同文件级联删除 commit_tasks（写入口硬前置，task-111925）：
//     当前无对外 commit delete 入口，将来新增时必须同时清关系，否则会留下
//     孤儿关系 / 复活旧镜像。
//
// 如果将来有确属故意的豁免，请在此处显式登记理由，而不是放宽规则。
//
// 已知局限（启发式 AST 扫描，不是完整 errcheck）：
//   - 不覆盖 `_, err := db.Exec(...)` 之后没有检查 err 的写法；
//   - 不覆盖 `row := db.QueryRow(...)` / `rows.Scan(...)` 忽略错误的路径；
//   - SQL 只按字符串字面量匹配，不追踪拼接/常量。
//
// 更完整的覆盖建议叠加 errcheck / staticcheck；本测试只锁住已复现的缺陷形态。
var (
	deleteCommitsRe     = regexp.MustCompile(`(?is)DELETE\s+FROM\s+(?:[\x60"']?main[\x60"']?\s*\.\s*)?[\x60"']?commits\b`)
	deleteCommitTasksRe = regexp.MustCompile(`(?is)DELETE\s+FROM\s+(?:[\x60"']?main[\x60"']?\s*\.\s*)?[\x60"']?commit_tasks\b`)
)

func TestWriteInvariants(t *testing.T) {
	const (
		replaceAllowed = "fts5_index" // 派生索引，不同步、可本地重建
	)
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	fset := token.NewFileSet()
	var violations []string
	walkErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "dist" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if perr != nil {
			return fmt.Errorf("parse %s: %w", path, perr)
		}
		rel, rerr := filepath.Rel(repoRoot, path)
		if rerr != nil {
			rel = path
		}
		if src, rerr := os.ReadFile(path); rerr == nil {
			// Match schema-qualified / quoted / whitespace variants, not just
			// the literal "DELETE FROM COMMITS".
			if deleteCommitsRe.Match(src) && !deleteCommitTasksRe.Match(src) {
				violations = append(violations, fmt.Sprintf("%s: 删除 commits 必须同文件级联删除 commit_tasks", rel))
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ExprStmt:
				if c, ok := x.X.(*ast.CallExpr); ok {
					if name := ignoredWriteCall(c); name != "" {
						violations = append(violations, fmt.Sprintf("%s:%d 丢弃写错误: %s", rel, fset.Position(x.Pos()).Line, name))
					}
				}
			case *ast.AssignStmt:
				if allBlankLHS(x.Lhs) && len(x.Rhs) == 1 {
					if c, ok := x.Rhs[0].(*ast.CallExpr); ok {
						if name := ignoredWriteCall(c); name != "" {
							violations = append(violations, fmt.Sprintf("%s:%d 显式丢弃写错误: %s", rel, fset.Position(x.Pos()).Line, name))
						}
					}
				}
			case *ast.DeferStmt:
				if name := ignoredWriteCall(x.Call); name != "" {
					violations = append(violations, fmt.Sprintf("%s:%d defer 丢弃写错误: %s", rel, fset.Position(x.Pos()).Line, name))
				}
			case *ast.GoStmt:
				if name := ignoredWriteCall(x.Call); name != "" {
					violations = append(violations, fmt.Sprintf("%s:%d go 丢弃写错误: %s", rel, fset.Position(x.Pos()).Line, name))
				}
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
				s, uerr := strconv.Unquote(x.Value)
				if uerr != nil {
					return true
				}
				upper := strings.ToUpper(s)
				if (strings.Contains(upper, "INSERT OR REPLACE") || strings.Contains(upper, "REPLACE INTO")) && !strings.Contains(strings.ToLower(s), replaceAllowed) {
					violations = append(violations, fmt.Sprintf("%s:%d 同步表禁止 INSERT OR REPLACE（仅允许 %s）", rel, fset.Position(x.Pos()).Line, replaceAllowed))
				}
			}
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatalf("scan repo: %v", walkErr)
	}
	if len(violations) > 0 {
		t.Fatalf("写路径不变量被破坏 (%d 处):\n  %s", len(violations), strings.Join(violations, "\n  "))
	}
}

// ignoredWriteCall 返回被丢弃错误的写调用名；不属于危险写调用时返回空串。
func ignoredWriteCall(c *ast.CallExpr) string {
	if c == nil {
		return ""
	}
	switch fn := c.Fun.(type) {
	case *ast.Ident:
		if fn.Name == "execBusy" {
			return "execBusy"
		}
	case *ast.SelectorExpr:
		if fn.Sel.Name == "Exec" || fn.Sel.Name == "ExecContext" {
			return "." + fn.Sel.Name
		}
	}
	return ""
}

func allBlankLHS(lhs []ast.Expr) bool {
	if len(lhs) == 0 {
		return false
	}
	for _, e := range lhs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name != "_" {
			return false
		}
	}
	return true
}
