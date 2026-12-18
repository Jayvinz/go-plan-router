// Package dashboard 内嵌面板页。
//
// 面板是纯 HTML + 内联 CSS/JS，没有构建步骤，也没有外部依赖 —— 它只是一份
// 字符串，随二进制发布。从原项目逐字搬过来（只加了实例标识），因为把一份
// 已经调好的 UI 重写一遍没有任何收益，却会引入新的 bug。
package dashboard

import _ "embed"

//go:embed index.html
var indexHTML []byte

// HTML 返回面板页内容。资源用 go:embed 编进二进制，永不缺失。
func HTML() []byte { return indexHTML }
