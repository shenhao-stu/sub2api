//go:build unit

package service

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 类型、文件名和链接各有一张表（officeMediaTypeCases、officeFileNameCases、officeLinkCases），
// 这里把每张表放到四种请求体里所有写这种值的位置上，再加上几个只在一种请求体里有的字段：
// Chat Completions 的 file.format、Messages 的 document.title、Responses 的 prompt.variables。

type officeValueShape struct {
	name string
	body func(value string) string
}

// officeMediaTypeFieldShapes 是 officeMediaTypeShapes 之外写类型的位置。
func officeMediaTypeFieldShapes() []officeValueShape {
	return []officeValueShape{
		{"gemini fileData mime_type", func(mime string) string {
			return officeGeminiBody(`{"file_data":{"mime_type":"` + mime + `","file_uri":"https://files.example/v1/files/abc"}}`)
		}},
		{"chat file format", func(mime string) string {
			return officeChatBody(`{"type":"file","file":{"file_id":"file-1","format":"` + mime + `"}}`)
		}},
		{"chat file data url", func(mime string) string {
			return officeChatBody(`{"type":"file","file":{"file_data":"data:` + mime + `;base64,AAAA"}}`)
		}},
		{"chat image_url data url", func(mime string) string {
			return officeChatBody(`{"type":"image_url","image_url":{"url":"data:` + mime + `;base64,AAAA"}}`)
		}},
		{"responses input_image data url", func(mime string) string {
			return officeResponsesBody(`{"type":"input_image","image_url":"data:` + mime + `;base64,AAAA"}`)
		}},
		{"messages image media_type", func(mime string) string {
			return officeMessagesBody(`{"type":"image","source":{"type":"base64","media_type":"` + mime + `","data":"AAAA"}}`)
		}},
	}
}

// officeFileNameShapes 是四种请求体里写文件名的位置。附件都只给了 file_id 或认不出的数据，
// 认得出只能靠名字。
func officeFileNameShapes() []officeValueShape {
	return []officeValueShape{
		{"gemini inlineData displayName", func(name string) string {
			return officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"AAAA","displayName":"` + name + `"}}`)
		}},
		{"gemini file_data display_name", func(name string) string {
			return officeGeminiBody(`{"file_data":{"file_uri":"https://files.example/v1/files/abc","display_name":"` + name + `"}}`)
		}},
		{"chat file filename", func(name string) string {
			return officeChatBody(`{"type":"file","file":{"file_id":"file-1","filename":"` + name + `"}}`)
		}},
		{"responses input_file name", func(name string) string {
			return officeResponsesBody(`{"type":"input_file","name":"` + name + `","file_id":"file-1"}`)
		}},
		{"messages document title", func(name string) string {
			return officeMessagesBody(`{"type":"document","title":"` + name + `","source":{"type":"file","file_id":"file_1"}}`)
		}},
		{"messages document name", func(name string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"file","file_id":"file_1"},"name":"` + name + `"}`)
		}},
	}
}

// officeLinkShapes 是四种请求体里写链接的位置。
func officeLinkShapes() []officeValueShape {
	return []officeValueShape{
		{"gemini fileData fileUri", func(link string) string {
			return officeGeminiBody(`{"fileData":{"mimeType":"application/octet-stream","fileUri":"` + link + `"}}`)
		}},
		{"chat image_url url", func(link string) string {
			return officeChatBody(`{"type":"image_url","image_url":{"url":"` + link + `"}}`)
		}},
		{"chat image_url string", func(link string) string {
			return officeChatBody(`{"type":"image_url","image_url":"` + link + `"}`)
		}},
		{"responses input_file file_url", func(link string) string {
			return officeResponsesBody(`{"type":"input_file","file_url":"` + link + `"}`)
		}},
		{"responses input_image image_url", func(link string) string {
			return officeResponsesBody(`{"type":"input_image","image_url":"` + link + `"}`)
		}},
		{"messages document url", func(link string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"url","url":"` + link + `"}}`)
		}},
	}
}

// officeLinkCases 里的值直接写进 JSON 字符串，所以可以带转义。
func officeLinkCases() (office, other []string) {
	office = []string{
		// 路径的最后一段。
		"https://files.example/a.docx",
		"https://files.example/docs/Q4.XLSM",
		"gs://bucket/reports/slides.pptx",
		"file:///C:/Users/me/a.rtf",
		"a.docx",
		"./dir/a.wps",
		// 百分号编码先解开。
		"https://files.example/a%2Edocx",
		"https://files.example/a%2edocx",
		"https://files.example/a.doc%78",
		"https://files.example/%E6%8A%A5%E5%91%8A.docx",
		"https://files.example/Q4%20report.xlsx%20",
		"https://files.example/%22a.docx%22",
		"https://files.example/a.docx%2E",
		"https://files.example/dir%2Fa.docx",
		// 分号后面是参数。
		"https://files.example/a.docx;jsessionid=abc.def",
		"https://files.example/a.docx;v=1?x=1",
		"https://files.example/a.docx;",
		"https://files.example/a%2Edocx;type=pdf",
		// 分号也可能是名字的一部分。
		"https://files.example/dl/Q3;Q4-report.docx",
		"https://files.example/dl/Q3;Q4%20report%2Edocx?x=1",
		"https://files.example/a.pdf;name=a.docx",
		"https://files.example/a.png;a.docx",
		"https://example.et/;a.et",
		// 结尾的斜杠不算一段。
		"https://files.example/a.docx/",
		"https://files.example/a.docx///",
		"https://files.example/a.docx/?download=1",
		"https://files.example/a.docx;v=1/",
		// 片段不看；有查询串不妨碍看路径。
		"https://files.example/a.docx#page=2",
		"https://files.example/a.docx?sig=abc.def&e=600",
		"https://files.example/a.docx?",
		// 查询串里每个参数的值。路径是别的东西也算，分不出返回的是文档还是它的衍生物。
		"https://files.example/download?file=a.docx",
		"https://files.example/thumbnail?src=a.docx",
		"https://files.example/export.pdf?source=a.docx",
		"https://files.example/docx/cover.png?from=a.docx&v=2",
		"https://files.example/get?v=2&file=a.pptx&x=1",
		"https://files.example/get?v=2;file=a.pptx;x=1",
		"https://files.example/get?a.xlsx",
		"https://files.example/get?x=1&a.xlsx",
		"https://files.example/get?file=a%2Edocx",
		"https://files.example/get?file=Q4+report.docx+",
		"https://files.example/get?file=%22a.docx%22",
		"https://files.example/get?file=a.docx#frag",
		"https://files.example/get?file=a.docx&",
		"https://files.example/get?file=a.pdf&file=a.docx",
		"https://files.example/get?file==a.docx",
		"https://files.example/get??file=a.docx",
		"https://files.example/a.pdf?name=a.docx/",
		// 参数的值是另一个链接：看它的路径和它自己的查询串。它的路径还有一层编码。
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.docx",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.docx%3Fsig%3Dabc%26e%3D1",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.docx%23p2",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa%252Edocx",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.docx%3Bv%3D1%2F",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fget%3Ffile%3Da.docx%26v%3D2",
		"https://proxy.example/fetch?url=https://files.example/a.docx?sig=abc",
		"https://proxy.example/fetch?w=200&url=https://files.example/dir/a.docx/",
		"https://files.example/get?file=a%252Edocx",
		// 预签名链接：对象的名字是一串编号，文件名在 Content-Disposition 里。
		"https://bucket.example/0b9f?response-content-disposition=attachment%3B%20filename%3D%22report.docx%22&X-Amz-Signature=abc",
		"https://bucket.example/0b9f?X-Amz-Signature=abc&response-content-disposition=attachment%3B+filename%2A%3DUTF-8%27%27%25E6%258A%25A5.docx",
		`https://bucket.example/0b9f?rscd=attachment; filename=\"a.docx\"`,
		"https://proxy.example/fetch?url=https%3A%2F%2Fbucket.example%2F0b9f%3Fresponse-content-disposition%3Dattachment%253B%2520filename%253D%2522a.docx%2522%26sig%3Dabc",
		// 写成 JSON 转义也一样。
		`https:\/\/files.example\/a.docx\/`,
		`https://files.example/a\u002edocx`,
		`https://files.example/a\u00252Edocx`,
		`https://files.example/get\u003ffile\u003da.docx`,
		// 主机名后面的路径和查询串照常看，主机名本身带不带表里的扩展名都一样。
		"https://example.et/a.et",
		"https://example.et/budget.et?v=2",
		"https://example.et?file=a.docx",
		"https://example.et/?file=a.docx",
		"https://u:p@example.et:8443/a.docx",
		"https://[::1]:8443/a.docx",
		"HTTPS://EXAMPLE.ET/A.DOCX",
		" https://example.et/a.docx",
		"//example.et/a.docx",
		"///a.docx",
		"file:///a.et",
		// 这两种 scheme 没有主机，后面直接是文件名。
		"file://report.docx",
		"FILE://report.docx",
		"attachment://report.xlsx",
		"attachment://report.xlsx?x=1",
		"https://h/fetch?url=attachment%3A%2F%2Freport.xlsx",
		"https://h/fetch?url=https%3A%2F%2Fexample.et%2Fa.xlsx",
		"https://h/fetch?url=//example.et/a.xlsx",
		"https://h/fetch?url=https%3A%2F%2Fexample.et%3Ffile%3Da.docx",
		// 没有 scheme 也不以 // 开头的值就是一个名字，和文件名分不开。
		"https://files.example/go?to=example.et",
		"budget.et",
	}
	other = []string{
		"", "/", "///", "?", "#", "?=", "?&&;;", "%", "%%%", "?%", "?+", ";", "?;=", "/;/",
		"https://files.example",
		"https://files.example/",
		"https://files.example/v1/files/abc",
		"https://files.example/a.pdf",
		"https://files.example/a.docx.pdf",
		"https://files.example/a.docx/preview.png",
		"https://files.example/docx/cover.png",
		"https://files.example/a.dot",
		"https://files.example/a.pot/",
		"https://example.com",
		"https://example.com/",
		"https://files.example/go?to=example.com",
		"mailto:a.docx@example.com",
		// 主机名不是文件名：.et 是埃塞俄比亚的顶级域名，也是表里的扩展名。
		"https://example.et",
		"https://example.et/",
		"https://example.et//",
		"HTTPS://EXAMPLE.ET",
		"//example.et",
		"//img.example.et?x=1",
		"https://cdn.gov.et/",
		"https://example.et?x=1",
		"https://example.et#a.docx",
		"https://example.et/#a.docx",
		"https://u:p@example.et:8443",
		"https://u:p@example.et:8443/",
		"https://a.docx@example.et",
		"https://example.et:443?v=1.et.pdf",
		" https://example.et",
		`\thttps://example.et`,
		"gs://bucket.et",
		"ftp://files.example.wps",
		"svn+ssh://example.dps/",
		"file://report.pdf",
		"files://report.docx",
		"https://files.example/a.docx;v=1.pdf/b.pdf;x",
		"https://report.docx",
		"https://report.docx/",
		"https://report.docx/download",
		// 参数的值是这样的链接时也一样，套几层都一样。
		"https://h/fetch?url=https%3A%2F%2Fexample.et",
		"https://h/fetch?url=https://example.et",
		"https://h/fetch?url=https%3A%2F%2Fexample.et%2F",
		"https://h/fetch?url=//example.et",
		"https://h/fetch?url=%2F%2Fexample.et&w=200",
		"https://h/fetch?url=https%3A%2F%2Fu%3Ap%40example.et%3A8443",
		"https://h/fetch?url=https%3A%2F%2Fh2%2Ffetch%3Furl%3Dhttps%253A%252F%252Fexample.et",
		"https://h/fetch?url=https%3A%2F%2Fh2%2Ffetch%3Furl%3Dhttps%253A%252F%252Fh3%252Ffetch%253Furl%253Dhttps%25253A%25252F%25252Fexample.et",
		"https://h/login?next=%2Fgo%3Fto%3Dhttps%3A%2F%2Fexample.et",
		"https://h/login?next=/go?to=https://example.et",
		// 路径只解一遍编码。
		"https://files.example/a%252Edocx",
		// 写得不对的编码原样留着。
		"https://files.example/a.docx%",
		"https://files.example/a.docx%2",
		"https://files.example/a.docx%zz",
		"https://files.example/a.doc%7",
		"https://files.example/a%2xdocx",
		// 解出来的字节是文件名的一部分。
		"https://files.example/a.docx%00.png",
		"https://files.example/a.docx%2Fpreview.png",
		"https://files.example/a%2Fdocx",
		"https://files.example/a.docx%3Fv=1",
		// 片段不看。
		"https://files.example/a.png#a.docx",
		"https://files.example/a.png#?file=a.docx",
		"https://files.example/view#/files/a.docx",
		// 查询串里只看参数的值，不看参数名。
		"https://files.example/get?a.docx=1",
		"https://files.example/get?a.docx=",
		"https://files.example/get?a.docx%3F=1",
		"https://files.example/get?x=1&a.docx%23=1",
		"https://files.example/get?docx",
		"https://files.example/get?file=a.pdf&type=docx",
		"https://files.example/get?file=a.docx.pdf",
		"https://files.example/get?file=a.docx%2Fpreview.png",
		"https://files.example/a.png?size=1.5x&fmt=webp",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=1.5",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.pdf%3Fsig%3Dabc.def",
		"https://proxy.example/fetch?url=https%3A%2F%2Ffiles.example%2Fa.docx%2Fpreview.png",
	}
	return office, other
}

// officeNestedLink 把 inner 一层层包成另一个链接的参数值，每包一层多一层百分号编码。
func officeNestedLink(inner string, levels int) string {
	for ; levels > 0; levels-- {
		inner = "https://proxy.example/fetch?w=200&url=" + url.QueryEscape(inner)
	}
	return inner
}

// officeFieldGroups 是只在一种请求体里有的几个字段。
func officeFieldGroups() (carries, plain []officeDetectGroup) {
	const inputFile = `{"type":"input_file","filename":"a.docx","file_id":"file-1"}`
	carries = []officeDetectGroup{
		// Chat Completions：经 LiteLLM 等转发的请求把类型放在 file.format 里。规则按附件对象定，
		// 别的附件对象里写了 format 也看。
		{"format", []officeDetectCase{
			{"chat file format", officeChatBody(`{"type":"file","file":{"file_id":"gs://bucket/0b9f","format":"` + officeTestDocx + `"}}`)},
			{"chat file format with parameters", officeChatBody(`{"type":"file","file":{"format":" Application/MSWord; charset=binary","file_data":"AAAA"}}`)},
			{"chat file format before a pdf name", officeChatBody(`{"type":"file","file":{"format":"application/vnd.ms-excel","filename":"a.pdf","file_id":"file-1"}}`)},
			{"chat input_file object format", officeChatBody(`{"type":"input_file","input_file":{"file_id":"file-1","format":"application/wps-office.et"}}`)},
			{"chat FORMAT", officeChatBody(`{"type":"file","file":{"file_id":"file-1","FORMAT":"application/rtf"}}`)},
			{"chat single part object", `{"messages":[{"role":"user","content":{"type":"file","file":{"file_id":"file-1","format":"application/x-tika-ooxml"}}}]}`},
			{"gemini inlineData format", officeGeminiBody(`{"inlineData":{"format":"application/msword","data":"AAAA"}}`)},
			{"messages source format", officeMessagesBody(`{"type":"document","source":{"type":"base64","format":"application/vnd.ms-office","data":"AAAA"}}`)},
		}},
		// Messages：document 块的 title 是文件名，和 name 一样只在内容块是附件时才算。
		{"title", []officeDetectCase{
			{"document with a file source", officeMessagesBody(`{"type":"document","title":"报告.docx","source":{"type":"file","file_id":"file_1"}}`)},
			{"title after the source, type last", officeMessagesBody(`{"source":{"type":"url","url":"https://files.example/v1/files/abc"},"title":"a.xlsx","type":"document"}`)},
			{"document with a plain text source", officeMessagesBody(`{"type":"document","title":"notes.docx","source":{"type":"text","media_type":"text/plain","data":"hello"}}`)},
			{"pdf document", officeMessagesBody(`{"type":"document","title":"a.docx","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}`)},
			{"quoted title with a trailing dot", officeMessagesBody(`{"type":"document","title":"\"Q4 report.pptx\".","source":{"type":"file","file_id":"file_1"}}`)},
			{"Title", officeMessagesBody(`{"Type":"document","Title":"a.rtf","Source":{"Type":"file","File_Id":"file_1"}}`)},
			{"document in a tool_result", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","title":"a.wps","source":{"type":"file","file_id":"file_1"}}]}`)},
			{"document without a source", officeMessagesBody(`{"type":"document","title":"a.docx"}`)},
			{"responses input_file title", officeResponsesBody(`{"type":"input_file","file_id":"file-1","title":"a.docx"}`)},
			{"chat file part title", officeChatBody(`{"type":"file","title":"a.docx","file":{"file_id":"file-1"}}`)},
			{"gemini part title beside fileData", officeGeminiBody(`{"fileData":{"fileUri":"https://files.example/v1/files/abc"},"title":"a.docx"}`)},
		}},
		// Responses：prompt.variables 的值可以是内容块。
		{"prompt variables", []officeDetectCase{
			{"input_file filename", `{"model":"gpt-5","prompt":{"id":"pmpt_1","version":"2","variables":{"report":` + inputFile + `}}}`},
			{"input_file file_url", `{"model":"gpt-5","prompt":{"id":"pmpt_1","variables":{"report":{"type":"input_file","file_url":"https://files.example/a.xlsx"}}}}`},
			{"input_file file_data", `{"model":"gpt-5","prompt":{"id":"pmpt_1","variables":{"report":{"type":"input_file","file_data":"data:application/msword;base64,AAAA"}}}}`},
			{"input_image data url", `{"model":"gpt-5","prompt":{"id":"pmpt_1","variables":{"picture":{"type":"input_image","image_url":"data:application/vnd.ms-powerpoint;base64,AAAA"}}}}`},
			{"beside an input", `{"model":"gpt-5","input":"读一下","prompt":{"variables":{"report":` + inputFile + `},"id":"pmpt_1"}}`},
			{"after string variables", `{"prompt":{"id":"pmpt_1","variables":{"city":"Paris","count":3,"report":` + inputFile + `}}}`},
			{"variable named like a key the scanner knows", `{"prompt":{"id":"pmpt_1","variables":{"content":` + inputFile + `}}}`},
			{"variable named variables", `{"prompt":{"id":"pmpt_1","variables":{"variables":` + inputFile + `}}}`},
			{"variable holding a list of parts", `{"prompt":{"id":"pmpt_1","variables":{"files":[{"type":"input_text","text":"hi"},` + inputFile + `]}}}`},
			{"Prompt Variables", `{"Prompt":{"Id":"pmpt_1","Variables":{"Report":{"Type":"input_file","Filename":"a.docx","File_Id":"file-1"}}}}`},
			{"request wrapper", `{"request":{"prompt":{"id":"pmpt_1","variables":{"report":` + inputFile + `}}}}`},
		}},
	}
	plain = []officeDetectGroup{
		{"format", []officeDetectCase{
			{"chat file pdf format", officeChatBody(`{"type":"file","file":{"file_id":"file-1","format":"application/pdf"}}`)},
			{"chat audio", officeChatBody(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}`)},
			{"chat audio with an office format", officeChatBody(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"application/msword"}}`)},
			{"format on a text part", officeChatBody(`{"type":"text","text":"hi","format":"application/msword"}`)},
			{"format beside the file object", officeChatBody(`{"type":"file","format":"application/msword","file":{"file_id":"file-1"}}`)},
			{"format is an object", officeChatBody(`{"type":"file","file":{"file_id":"file-1","format":{"type":"application/msword"}}}`)},
			{"response_format", `{"model":"gpt-5","response_format":{"type":"json_schema","format":"application/msword","json_schema":{"name":"a.docx"}},"messages":[{"role":"user","content":"hi"}]}`},
			{"responses text format", `{"model":"gpt-5","text":{"format":{"type":"json_schema","name":"report.docx","format":"application/msword"}},"input":"hi"}`},
			{"tool arguments", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"upload","input":{"file":{"format":"application/msword","filename":"a.docx"}}}]}]}`},
			{"tool declaration", `{"contents":[{"parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"upload","parameters":{"type":"OBJECT","properties":{"file":{"type":"OBJECT","properties":{"format":{"type":"STRING","format":"application/msword"}}}}}}]}]}`},
			{"tool result", officeGeminiBody(`{"functionResponse":{"name":"stat","response":{"file":{"format":"application/msword"}}}}`)},
		}},
		{"title", []officeDetectCase{
			{"text block", officeMessagesBody(`{"type":"text","text":"hi","title":"a.docx"}`)},
			{"message", `{"messages":[{"role":"user","title":"a.docx","content":"hi"}]}`},
			{"request", `{"title":"a.docx","messages":[{"role":"user","content":"hi"}]}`},
			{"inside the source", officeMessagesBody(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw==","title":"a.docx"}}`)},
			{"pdf title", officeMessagesBody(`{"type":"document","title":"a.pdf","source":{"type":"file","file_id":"file_1"}}`)},
			{"title without an extension", officeMessagesBody(`{"type":"document","title":"Quarterly report. Final","source":{"type":"file","file_id":"file_1"}}`)},
			{"template extension the table leaves out", officeMessagesBody(`{"type":"document","title":"graph.dot","source":{"type":"file","file_id":"file_1"}}`)},
			{"title is not a string", officeMessagesBody(`{"type":"document","title":["a.docx"],"source":{"type":"file","file_id":"file_1"}}`)},
			{"search result", officeMessagesBody(`{"type":"search_result","source":"https://files.example/a.docx","title":"a.docx","content":[{"type":"text","text":"..."}]}`)},
			{"web search result", `{"messages":[{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"s1","content":[{"type":"web_search_result","url":"https://files.example/a.docx","title":"a.docx","encrypted_content":"abc"}]}]}]}`},
			{"citation", officeMessagesBody(`{"type":"text","text":"见第 2 页","citations":[{"type":"page_location","cited_text":"...","document_index":0,"document_title":"a.docx","title":"a.docx"}]}`)},
			{"tool arguments", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"save","input":{"type":"document","title":"a.docx","source":{"type":"file","file_id":"file_1"}}}]}]}`},
			{"tool result text", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":"{\"type\":\"document\",\"title\":\"a.docx\"}"}`)},
			{"gemini text part", officeGeminiBody(`{"text":"hi","title":"a.docx"}`)},
			{"chat text part", officeChatBody(`{"type":"text","text":"hi","title":"a.docx"}`)},
		}},
		{"prompt variables", []officeDetectCase{
			{"string variables", `{"model":"gpt-5","prompt":{"id":"pmpt_1","variables":{"file":"a.docx","type":"application/msword","url":"https://files.example/a.docx","file_data":"data:application/msword;base64,AAAA"}}}`},
			{"legacy prompt text", `{"model":"gpt-3.5-turbo-instruct","prompt":"总结 a.docx，类型 application/msword"}`},
			{"legacy prompt list", `{"model":"gpt-3.5-turbo-instruct","prompt":["a.docx",{"variables":{"report":` + inputFile + `}}]}`},
			{"prompt id and version", `{"prompt":{"id":"a.docx","version":"report.docx"},"input":"hi"}`},
			{"part outside variables", `{"prompt":{"id":"pmpt_1","metadata":` + inputFile + `,"input":[` + inputFile + `],"content":[` + inputFile + `]}}`},
			{"variables on the request", `{"variables":{"report":` + inputFile + `},"input":"hi"}`},
			{"variables as a list", `{"prompt":{"id":"pmpt_1","variables":[` + inputFile + `]}}`},
			{"variables as a list of maps", `{"prompt":{"id":"pmpt_1","variables":[{"report":` + inputFile + `}]}}`},
			{"map of parts outside variables", `{"prompt":{"id":"pmpt_1","metadata":{"report":` + inputFile + `},"inputs":{"report":` + inputFile + `}}}`},
			{"part nested inside a variable", `{"prompt":{"id":"pmpt_1","variables":{"report":{"wrapper":` + inputFile + `}}}}`},
			{"list nested inside a list", `{"prompt":{"id":"pmpt_1","variables":{"files":[[` + inputFile + `]]}}}`},
			{"pdf variable", `{"prompt":{"id":"pmpt_1","variables":{"report":{"type":"input_file","filename":"a.pdf","file_id":"file-1"}}}}`},
			{"image variable", `{"prompt":{"id":"pmpt_1","variables":{"picture":{"type":"input_image","image_url":"data:image/png;base64,iVBORw=="}}}}`},
			{"text variable", `{"prompt":{"id":"pmpt_1","variables":{"note":{"type":"input_text","text":"a.docx 的类型是 application/msword"}}}}`},
			{"prompt inside a message", `{"input":[{"role":"user","prompt":{"variables":{"report":` + inputFile + `}},"content":"hi"}]}`},
			{"prompt inside tool arguments", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"run","input":{"prompt":{"variables":{"report":` + inputFile + `}}}}]}]}`},
		}},
	}
	return carries, plain
}

// officeFieldBodies 汇总这个文件里写明了结论的请求体。
func officeFieldBodies() (carries, plain []string) {
	add := func(shapes []officeValueShape, office, other []string) {
		for _, shape := range shapes {
			for _, value := range office {
				carries = append(carries, shape.body(value))
			}
			for _, value := range other {
				plain = append(plain, shape.body(value))
			}
		}
	}
	officeTypes, otherTypes := officeMediaTypeCases()
	add(officeMediaTypeFieldShapes(), officeTypes, otherTypes)
	officeNames, otherNames := officeFileNameCases()
	add(officeFileNameShapes(), officeNames, otherNames)
	officeLinks, otherLinks := officeLinkCases()
	add(officeLinkShapes(), officeLinks, otherLinks)
	// 参数值里的链接最多往里看三层：第三层只看路径，不再拆它的查询串。
	for levels := 0; levels <= 6; levels++ {
		for _, inner := range []struct {
			link   string
			levels int
		}{
			{"https://files.example/get?file=a.docx&v=2", requestFeatureMaxLinkDepth - 1},
			{"https://files.example/a.docx", requestFeatureMaxLinkDepth},
			{"https://example.et", -1},
		} {
			link := officeNestedLink(inner.link, levels)
			if levels <= inner.levels {
				add(officeLinkShapes(), []string{link}, nil)
			} else {
				add(officeLinkShapes(), nil, []string{link})
			}
		}
	}

	groupCarries, groupPlain := officeFieldGroups()
	for _, group := range groupCarries {
		for _, tc := range group.cases {
			carries = append(carries, tc.body)
		}
	}
	for _, group := range groupPlain {
		for _, tc := range group.cases {
			plain = append(plain, tc.body)
		}
	}
	return carries, plain
}

func runOfficeValueShapes(t *testing.T, shapes []officeValueShape, office, other []string) {
	t.Helper()
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			for _, value := range office {
				require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(shape.body(value))), value)
			}
			for _, value := range other {
				require.Empty(t, DetectRequestFeatures([]byte(shape.body(value))), value)
			}
		})
	}
}

func TestDetectRequestFeatures_OfficeMediaTypeFields(t *testing.T) {
	office, other := officeMediaTypeCases()
	runOfficeValueShapes(t, officeMediaTypeFieldShapes(), office, other)

	// 这次加进表里的类型，逐个点名：表改了它们还在。
	for _, mediaType := range []string{
		"application/vnd.ms-office", "application/x-rtf", "text/richtext", "application/excel", "application/x-excel",
		"application/doc", "application/x-tika-msoffice", "application/x-tika-ooxml", "application/x-ole-storage",
		"application/wps-office.docx", "application/wps-office.et",
	} {
		require.Contains(t, office, mediaType)
		require.True(t, requestFeatureOfficeMediaType([]byte(mediaType)), mediaType)
		require.True(t, requestFeatureOfficeMediaType([]byte(strings.ToUpper(mediaType)+" ; x=1")), mediaType)
		require.False(t, requestFeatureOfficeMediaType([]byte(mediaType+"/x")), mediaType)
		require.False(t, requestFeatureOfficeMediaType([]byte("x-"+mediaType)), mediaType)
	}
}

func TestDetectRequestFeatures_OfficeFileNameFields(t *testing.T) {
	office, other := officeFileNameCases()
	runOfficeValueShapes(t, officeFileNameShapes(), office, other)

	for _, extension := range []string{".xlam", ".xla", ".sldx", ".sldm", ".ppam", ".wps", ".et", ".dps", ".fodt", ".fods", ".fodp"} {
		for _, name := range []string{"a" + extension, "报告" + strings.ToUpper(extension), "a.pdf" + extension, `"a` + extension + `".`} {
			require.True(t, requestFeatureOfficeFileName([]byte(name)), name)
		}
		for _, name := range []string{"a" + extension + "x", "a" + extension + ".pdf", extension[1:], "a" + extension[:len(extension)-1]} {
			if name == "a.xla" { // .xlam 去掉最后一个字母是 .xla，也在表里
				continue
			}
			require.False(t, requestFeatureOfficeFileName([]byte(name)), name)
		}
	}
	// .dot 与 .pot 不收。
	for _, name := range []string{"a.dot", "a.pot", "A.DOT", "a.pot.", `"a.dot"`} {
		require.False(t, requestFeatureOfficeFileName([]byte(name)), name)
	}
}

func TestRequestFeatureTrimFileName(t *testing.T) {
	for name, want := range map[string]string{
		"":                    "",
		"a.docx":              "a.docx",
		"a.docx.":             "a.docx",
		"a.docx. . .":         "a.docx",
		" a.docx\t\r\n":       "a.docx",
		`"a.docx"`:            "a.docx",
		`'a.docx'`:            "a.docx",
		`"'a.docx'".`:         "a.docx",
		` " ' a.docx . " ' `:  "a.docx",
		"a.docx\u00a0.\u3000": "a.docx",
		" '\u3000\" a.docx":   "a.docx",
		"a.docx\". \u3000.'":  "a.docx",
		`a "b".docx`:          `a "b".docx`,
		".docx":               ".docx",
		"..docx":              "..docx",
		"...":                 "",
		`"`:                   "",
		` '."`:                "",
		"a.docx/":             "a.docx/",
		"a.docx.\xff":         "a.docx.\xff",
	} {
		input := []byte(name)
		require.Equal(t, want, string(requestFeatureTrimFileName(input)), "%q", name)
		require.Equal(t, name, string(input), "the name itself is left alone")
	}
}

func TestDetectRequestFeatures_OfficeLinks(t *testing.T) {
	office, other := officeLinkCases()
	runOfficeValueShapes(t, officeLinkShapes(), office, other)

	// 参数的值是另一个链接时往里看，最多三层：第三层的链接只看路径，不再拆它的查询串。
	// 主机名套在第几层都不是文件名。
	detect := func(link string) bool {
		return DetectRequestFeatures([]byte(officeResponsesBody(`{"type":"input_file","file_url":"`+link+`"}`))) != nil
	}
	for levels := 0; levels <= 6; levels++ {
		inQuery := officeNestedLink("https://files.example/get?file=a.docx&v=2", levels)
		require.Equal(t, levels < requestFeatureMaxLinkDepth, detect(inQuery), "%d levels: %s", levels, inQuery)
		inPath := officeNestedLink("https://files.example/a.docx", levels)
		require.Equal(t, levels <= requestFeatureMaxLinkDepth, detect(inPath), "%d levels: %s", levels, inPath)
		host := officeNestedLink("https://example.et", levels)
		require.False(t, detect(host), "%d levels: %s", levels, host)
	}
}

func TestRequestFeatureLinkPath(t *testing.T) {
	for _, tc := range []struct {
		link, path string
		authority  bool
	}{
		{"https://example.et", "", true},
		{"https://example.et/", "/", true},
		{"https://example.et/a/b.docx", "/a/b.docx", true},
		{"HTTPS://EXAMPLE.ET/A", "/A", true},
		{"https://u:p@example.et:8443", "", true},
		{"https://u:p@example.et:8443/x", "/x", true},
		{"https://[::1]:8443/a.docx", "/a.docx", true},
		{"//example.et", "", true},
		{"//example.et/a", "/a", true},
		{"///a.docx", "/a.docx", true},
		{"//", "", true},
		{"file:///C:/a.docx", "/C:/a.docx", true},
		{"gs://bucket/a.docx", "/a.docx", true},
		{"svn+ssh://h.x-y/p", "/p", true},
		{"a1+.-://h/p", "/p", true},
		{" \t\r\nhttps://example.et/a", "/a", true},
		// file 和 attachment 没有主机：后面没有斜杠时，那一段是文件名。
		{"file://a.docx", "a.docx", true},
		{"Attachment://a.docx", "a.docx", true},
		{"file://host/a.docx", "/a.docx", true},
		{"file:///a.docx", "/a.docx", true},
		{"file://", "", true},
		{"files://a.docx", "", true},
		// 没有 authority 的原样返回。
		{"", "", false},
		{"a.docx", "a.docx", false},
		{"dir/a.docx", "dir/a.docx", false},
		{"/x/a.docx", "/x/a.docx", false},
		{"./a.docx", "./a.docx", false},
		{" a.docx", " a.docx", false},
		{"example.et", "example.et", false},
		{"example.et/a", "example.et/a", false},
		{"https:/example.et", "https:/example.et", false},
		{"https:example.et", "https:example.et", false},
		{"https:", "https:", false},
		{"https", "https", false},
		{"mailto:a@example.et", "mailto:a@example.et", false},
		{"C:\\Users\\a.docx", "C:\\Users\\a.docx", false},
		{"://example.et", "://example.et", false},
		{"1http://example.et", "1http://example.et", false},
		{"a:b://example.et", "a:b://example.et", false},
		{"é://example.et", "é://example.et", false},
		{"\u00a0https://example.et", "\u00a0https://example.et", false},
		{"x//example.et", "x//example.et", false},
		{"/", "/", false},
	} {
		input := []byte(tc.link)
		path, authority := requestFeatureLinkPath(input)
		require.Equal(t, tc.path, string(path), "%q", tc.link)
		require.Equal(t, tc.authority, authority, "%q", tc.link)
		require.Equal(t, tc.link, string(input))
		// 参照实现各写各的，结论要一样。
		require.Equal(t, tc.authority, officeRefHasAuthority(tc.link), "%q", tc.link)
		require.Equal(t, requestFeatureOfficeLinkName(input), slices.ContainsFunc(officeRefLinkNames(tc.link), officeRefIsFileName), "%q", tc.link)
	}
}

// 整个请求体的链接里可能带扩展名的参数超过 requestFeatureMaxLinkParameters 个时不再逐个看，
// 直接算有；不可能带扩展名的参数不占数。
func TestDetectRequestFeatures_OfficeLinkParameterLimit(t *testing.T) {
	const limit = requestFeatureMaxLinkParameters
	detect := func(parameter string, count int, last string) bool {
		perLink := min(128, 3840/len(parameter))
		part := func(query string) string {
			return `{"type":"image_url","image_url":{"url":"https://files.example/i.png?` + query + `"}}`
		}
		var parts []string
		for ; count > 0; count -= perLink {
			parts = append(parts, part(strings.Repeat(parameter, min(count, perLink))))
		}
		return DetectRequestFeatures([]byte(officeChatBody(strings.Join(append(parts, part(last)), ",")))) != nil
	}
	require.False(t, detect("v=1.5&", limit, ""))
	require.True(t, detect("v=1.5&", limit+1, ""))
	require.False(t, detect("v=1&", 4*limit, ""), "none of these can be a file name")
	require.False(t, detect("+&%41&", 4*limit, ""))
	require.True(t, detect("v=1&", 4*limit, "file=a.docx"), "a name after them is still found")
	// 套着的链接里的参数一样占数：每个外层参数里有两个。
	require.False(t, detect("u=/x?v=1.5%26v=1.5&", limit/3, ""))
	require.True(t, detect("u=/x?v=1.5%26v=1.5&", limit/3+1, ""))
	// 长的参数一个顶几个：64 个字节以内算一个，每满 64 个再多算一个。
	long := func(value int) string { return "v=" + strings.Repeat("a", value-2) + ".b&" }
	require.False(t, detect(long(63), limit, ""))
	require.False(t, detect(long(64), limit/2, ""))
	require.True(t, detect(long(64), limit/2+1, ""))
}

// 链接只解码开头的 requestFeatureMaxNameBytes 字节。落在这一段里的路径和写完了的参数照常看，
// 被截断的那一段不看：它后面可能还有 .pdf。
func TestDetectRequestFeatures_OfficeLinkLimit(t *testing.T) {
	detect := func(link string) bool {
		got := DetectRequestFeatures([]byte(officeResponsesBody(`{"type":"input_file","file_url":"`+link+`"}`))) != nil
		for _, shape := range officeLinkShapes() {
			require.Equal(t, got, DetectRequestFeatures([]byte(shape.body(link))) != nil, shape.name)
		}
		return got
	}
	pad := func(prefix, suffix string) string {
		return prefix + strings.Repeat("s", requestFeatureMaxNameBytes-len(prefix)-len(suffix)) + suffix
	}
	long := strings.Repeat("s", 9000)

	require.True(t, detect("https://files.example/a.docx?sig="+long), "the path is complete")
	require.True(t, detect("https://files.example/get?file=a.docx&sig="+long), "the parameter is complete")
	require.True(t, detect("https://files.example/get?file=a.docx;sig="+long), "the parameter is complete")
	require.True(t, detect("https://files.example/get?file=a.docx#"+long), "the fragment is not part of the link")
	require.True(t, detect("https://files.example/a.docx#"+long), "the fragment is not part of the link")
	require.True(t, detect("https://files.example/get?sig="+strings.Repeat("s", 3000)+"&file=a.docx&more="+long), "a later parameter within the limit")
	require.False(t, detect("https://files.example/get?sig="+long+"&file=a.docx"), "the parameter lies beyond the limit")
	require.False(t, detect("https://files.example/"+long+"/a.docx"), "the path does not end within the limit")

	// 恰好截在 a.docx 后面，后面其实还有 .pdf 或别的字符。
	for _, rest := range []string{".pdf", "x", "/preview.png", "%2Epdf"} {
		require.False(t, detect(pad("https://files.example/", "a.docx")+rest), "path cut before %q", rest)
		require.False(t, detect(pad("https://files.example/get?x=", "&file=a.docx")+rest), "parameter cut before %q", rest)
		require.False(t, detect(pad("https://files.example/get?file=", "a.docx")+rest), "parameter cut before %q", rest)
	}
	// 正好写完的不受影响：整个链接就是上限那么长，或者结束这一段的那个字符还在上限以内。
	require.True(t, detect(pad("https://files.example/", "a.docx")))
	require.True(t, detect(pad("https://files.example/get?x=", "&file=a.docx")))
	require.True(t, detect(pad("https://files.example/", "a.docx?")+"v=1"))
	require.True(t, detect(pad("https://files.example/", "a.docx#")+"p2"))
	require.True(t, detect(pad("https://files.example/get?x=", "&file=a.docx&")+"v=1"))
	require.True(t, detect(pad("https://files.example/get?x=", "&file=a.docx#")+"p2"))
	// 结束它的字符落在上限之外就看不到了，和后面跟着 .pdf 分不开。
	require.False(t, detect(pad("https://files.example/", "a.docx")+"?v=1"))
	require.False(t, detect(pad("https://files.example/", "a.docx")+"#p2"))
	require.False(t, detect(pad("https://files.example/get?x=", "&file=a.docx")+"&v=1"))

	// 百分号编码多的长链接：每个参数各自解码，都放得下。
	encoded := "https://files.example/get?a=" + strings.Repeat("%41", 1300) + "&file=%61%2E%64%6F%63%78"
	require.Less(t, len(encoded), requestFeatureMaxNameBytes)
	require.True(t, detect(encoded))
	require.True(t, detect("https://files.example/"+strings.Repeat("%2F", 1300)+"%61%2E%64%6F%63%78"))
}

func TestRequestFeatureAppendPercentDecoded(t *testing.T) {
	for _, tc := range []struct {
		text, path, query string
	}{
		{"", "", ""},
		{"a.docx", "a.docx", "a.docx"},
		{"a%2Edocx", "a.docx", "a.docx"},
		{"a%2edocx", "a.docx", "a.docx"},
		{"%41%42%43", "ABC", "ABC"},
		{"a+b%2Bc", "a+b+c", "a b+c"},
		{"%E6%8A%A5", "报", "报"},
		{"%00%ff", "\x00\xff", "\x00\xff"},
		{"%", "%", "%"},
		{"%4", "%4", "%4"},
		{"%zz", "%zz", "%zz"},
		{"%4z%41", "%4zA", "%4zA"},
		{"%%41", "%A", "%A"},
		{"%2%41", "%2A", "%2A"},
		{"%25", "%", "%"},
		{"%252E", "%2E", "%2E"},
		{"100%", "100%", "100%"},
		{"a%2", "a%2", "a%2"},
	} {
		var buffer [64]byte
		input := []byte(tc.text)
		require.Equal(t, tc.path, string(requestFeatureAppendPercentDecoded(buffer[:0], input, false)), "%q", tc.text)
		require.Equal(t, tc.query, string(requestFeatureAppendPercentDecoded(buffer[:0], input, true)), "%q", tc.text)
		require.Equal(t, tc.text, string(input))
		// 写得对的编码和 net/url 解出来的一样。
		if decoded, err := url.PathUnescape(tc.text); err == nil {
			require.Equal(t, decoded, tc.path, "%q", tc.text)
		}
		if decoded, err := url.QueryUnescape(tc.text); err == nil {
			require.Equal(t, decoded, tc.query, "%q", tc.text)
		}
	}
}

func TestDetectRequestFeatures_OfficeFields(t *testing.T) {
	carries, plain := officeFieldGroups()
	t.Run("carries", func(t *testing.T) { runOfficeDetectGroups(t, true, carries) })
	t.Run("plain", func(t *testing.T) { runOfficeDetectGroups(t, false, plain) })
}

// 看名字和链接不分配内存：解百分号编码用的是栈上的缓冲区。
func TestDetectRequestFeatures_OfficeLinksDoNotAllocate(t *testing.T) {
	office, other := officeLinkCases()
	var bodies [][]byte
	for _, link := range append(office, other...) {
		if strings.Contains(link, `\`) {
			continue // 带 JSON 转义的链接要先解码到新的缓冲区里，原来就分配
		}
		for _, shape := range officeLinkShapes() {
			bodies = append(bodies, []byte(shape.body(link)))
		}
	}
	bodies = append(bodies, []byte(officeResponsesBody(`{"type":"input_file","file_url":"`+officeNestedLink("https://files.example/get?file=a.pdf&v=2", 6)+`"}`)))
	// 一份一份量。AllocsPerRun 数的是整个进程的分配，同一个包里别的测试留下的后台协程也算
	// 在内；量的那一段越短，越不会把它们数进来，而被测代码真有分配的话每次调用至少一次。
	for _, body := range bodies {
		allocations := testing.AllocsPerRun(50, func() { requestBodyCarriesOfficeDocument(body) })
		require.Zero(t, allocations, "%s", body)
	}
}
