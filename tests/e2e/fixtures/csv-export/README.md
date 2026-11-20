# csv-export 验收夹具

“修复 CSV 导出”端到端验收用的独立小型 Go 模块（`module csvexport`）。自带 `go.mod`，因此不属于根模块，根目录 `go test ./...` 不会编译或运行它。E2E 测试应把本目录复制到临时 Git 仓库后再派工。

## 预置缺陷

| 缺陷 | 失败用例 | 期望行为 |
| --- | --- | --- |
| 空订单导出多出一行空行 | `TestExportEmptyOrdersWritesOnlyHeader` | 只输出 `id,customer,amount\n` |
| 含逗号/双引号的字段未转义 | `TestExportEscapesSpecialCharacters` | 按 RFC 4180 加引号并把 `"` 写成 `""` |

`TestExportSimpleOrders` 与 `TestExportSingleOrder` 在修复前后都应通过，用来发现修复引入的回归。

## 验证

```sh
cd tests/e2e/fixtures/csv-export
go test ./...   # 修复前：只有上面两个用例失败；修复后：全部通过
```
