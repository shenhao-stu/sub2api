//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
)

const (
	officeTestDocx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	officeTestXlsx = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	officeTestPptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

// 四种入口各自的请求体外壳，参数是 parts / content 数组里的元素。
func officeGeminiBody(parts ...string) string {
	return `{"contents":[{"role":"user","parts":[` + strings.Join(parts, ",") + `]}],"generationConfig":{"temperature":0.2}}`
}

func officeChatBody(parts ...string) string {
	return `{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`
}

func officeResponsesBody(parts ...string) string {
	return `{"model":"gpt-5","instructions":"You are helpful.","input":[{"type":"message","role":"user","content":[` + strings.Join(parts, ",") + `]}]}`
}

func officeMessagesBody(blocks ...string) string {
	return `{"model":"claude-sonnet-4-5","max_tokens":1024,"system":"You are helpful.","messages":[{"role":"user","content":[` + strings.Join(blocks, ",") + `]}]}`
}

type officeDetectCase struct {
	name string
	body string
}

type officeDetectGroup struct {
	name  string
	cases []officeDetectCase
}

func runOfficeDetectGroups(t *testing.T, want bool, groups []officeDetectGroup) {
	t.Helper()
	for _, group := range groups {
		t.Run(group.name, func(t *testing.T) {
			for _, tc := range group.cases {
				t.Run(tc.name, func(t *testing.T) {
					features := DetectRequestFeatures([]byte(tc.body))
					if want {
						require.Equal(t, []string{RequestFeatureOfficeDocument}, features, tc.body)
					} else {
						require.Empty(t, features, tc.body)
					}
				})
			}
		})
	}
}

// 这些请求体都带着 Office 文档，按原始字节比对时认不出来。
func TestDetectRequestFeatures_OfficeDocumentMissed(t *testing.T) {
	runOfficeDetectGroups(t, true, officeMissedGroups())
}

func officeMissedGroups() []officeDetectGroup {
	return []officeDetectGroup{
		{"escaped slash", []officeDetectCase{
			{"gemini mimeType", officeGeminiBody(`{"inlineData":{"mimeType":"application\/msword","data":"0M8R4A=="}}`)},
			{"chat file data url", officeChatBody(`{"type":"file","file":{"file_data":"data:application\/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,UEsDBA=="}}`)},
			{"responses file_data data url", officeResponsesBody(`{"type":"input_file","file_data":"data:application\/vnd.ms-excel;base64,0M8R4A=="}`)},
			{"messages media_type", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application\/vnd.openxmlformats-officedocument.spreadsheetml.sheet","data":"UEsDBA=="}}`)},
			{"unicode escaped slash", officeGeminiBody(`{"inlineData":{"mimeType":"application\u002fmsword","data":"0M8R4A=="}}`)},
			{"unicode escaped letter", officeGeminiBody(`{"inlineData":{"mimeType":"\u0061pplication/rtf","data":"e1xydGY="}}`)},
		}},
		{"letter case", []officeDetectCase{
			{"gemini upper", officeGeminiBody(`{"inlineData":{"mimeType":"APPLICATION/MSWORD","data":"0M8R4A=="}}`)},
			{"gemini capitalised", officeGeminiBody(`{"inlineData":{"mimeType":"Application/msword","data":"0M8R4A=="}}`)},
			{"messages mixed", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"Application/Vnd.Ms-Excel","data":"0M8R4A=="}}`)},
			{"chat upper data prefix", officeChatBody(`{"type":"file","file":{"file_data":"DATA:application/msword;base64,0M8R4A=="}}`)},
			{"responses mixed data url", officeResponsesBody(`{"type":"input_file","file_data":"Data:Application/RTF;base64,e1xydGY="}`)},
		}},
		{"alias type", []officeDetectCase{
			{"text/rtf", officeGeminiBody(`{"inlineData":{"mimeType":"text/rtf","data":"e1xydGY="}}`)},
			{"application/x-msexcel", officeGeminiBody(`{"inlineData":{"mimeType":"application/x-msexcel","data":"0M8R4A=="}}`)},
			{"application/msexcel", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/msexcel","data":"0M8R4A=="}}`)},
			{"application/x-msword", officeChatBody(`{"type":"file","file":{"file_data":"data:application/x-msword;base64,0M8R4A=="}}`)},
			{"application/msword-template", officeGeminiBody(`{"inlineData":{"mimeType":"application/msword-template","data":"0M8R4A=="}}`)},
			{"application/x-mspowerpoint", officeResponsesBody(`{"type":"input_file","file_data":"data:application/x-mspowerpoint;base64,0M8R4A=="}`)},
			{"application/mspowerpoint", officeGeminiBody(`{"inlineData":{"mimeType":"application/mspowerpoint","data":"0M8R4A=="}}`)},
			{"application/powerpoint", officeGeminiBody(`{"inlineData":{"mimeType":"application/powerpoint","data":"0M8R4A=="}}`)},
			{"application/x-vnd.oasis.opendocument.text", officeGeminiBody(`{"inlineData":{"mimeType":"application/x-vnd.oasis.opendocument.text","data":"UEsDBA=="}}`)},
		}},
		{"padding and escapes", []officeDetectCase{
			{"spaces around mime", officeGeminiBody(`{"inlineData":{"mimeType":" application/msword ","data":"0M8R4A=="}}`)},
			{"escaped newline after mime", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/vnd.ms-excel\n","data":"0M8R4A=="}}`)},
			{"space before data url", officeChatBody(`{"type":"file","file":{"file_data":" data:application/msword;base64,0M8R4A=="}}`)},
			{"space inside data url", officeResponsesBody(`{"type":"input_file","file_data":"data: application/msword ;base64,0M8R4A=="}`)},
			{"filename with trailing space", officeResponsesBody(`{"type":"input_file","filename":"a.docx ","file_data":"UEsDBA=="}`)},
			{"filename with escaped letter", officeResponsesBody(`{"type":"input_file","filename":"report.doc\u0078","file_data":"UEsDBA=="}`)},
			{"filename with escaped dot", officeChatBody(`{"type":"file","file":{"filename":"report\u002exlsx","file_data":"UEsDBA=="}}`)},
			{"escaped key", officeResponsesBody(`{"type":"input_file","file\u006eame":"a.docx","file_data":"UEsDBA=="}`)},
		}},
		{"key names", []officeDetectCase{
			{"chat file_name", officeChatBody(`{"type":"file","file":{"file_name":"a.docx","file_data":"UEsDBA=="}}`)},
			{"gemini displayName", officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"UEsDBA==","displayName":"a.docx"}}`)},
			{"gemini display_name", officeGeminiBody(`{"file_data":{"mime_type":"application/octet-stream","file_uri":"https://files.example/v1/files/abc","display_name":"plan.pptx"}}`)},
			{"gemini octet-stream name", officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"UEsDBA==","name":"a.xlsx"}}`)},
			{"chat octet-stream name", officeChatBody(`{"type":"file","file":{"name":"report.docx","file_data":"data:application/octet-stream;base64,UEsDBA=="}}`)},
			{"responses octet-stream name", officeResponsesBody(`{"type":"input_file","name":"a.xlsx","file_data":"data:application/octet-stream;base64,UEsDBA=="}`)},
			{"messages octet-stream name", officeMessagesBody(`{"type":"document","name":"a.docx","source":{"type":"base64","media_type":"application/octet-stream","data":"UEsDBA=="}}`)},
			{"messages source name", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/octet-stream","data":"UEsDBA==","name":"a.doc"}}`)},
		}},
	}
}

// 这些请求体只是提到了 Office 类型或文件名，没有附带文档，按原始字节比对时会被当成带了。
func TestDetectRequestFeatures_OfficeDocumentMistaken(t *testing.T) {
	runOfficeDetectGroups(t, false, officeMistakenGroups())
}

func officeMistakenGroups() []officeDetectGroup {
	return []officeDetectGroup{
		{"text body", []officeDetectCase{
			{"gemini text is a mime", officeGeminiBody(`{"text":"application/msword"}`)},
			{"gemini text starts with mime and parameter", officeGeminiBody(`{"text":"application/rtf; charset=utf-8 是什么类型"}`)},
			{"gemini system instruction", `{"systemInstruction":{"parts":[{"text":"application/msword"}]},"contents":[{"parts":[{"text":"hi"}]}]}`},
			{"chat string content starts with data url", `{"messages":[{"role":"user","content":"data:application/msword;base64,0M8R4A== 这个开头是什么"}]}`},
			{"chat text part", officeChatBody(`{"type":"text","text":"application/vnd.ms-excel"}`)},
			{"responses string input", `{"model":"gpt-5","input":"application/msword"}`},
			{"responses instructions", `{"model":"gpt-5","instructions":"application/rtf;","input":"hi"}`},
			{"responses input_text", officeResponsesBody(`{"type":"input_text","text":"data:application/msword;base64,"}`)},
			{"responses tool output string", `{"input":[{"type":"function_call_output","call_id":"c1","output":"application/rtf; charset=binary"}]}`},
			{"messages text block", officeMessagesBody(`{"type":"text","text":"` + officeTestDocx + `"}`)},
			{"messages system", `{"system":"application/msword","messages":[{"role":"user","content":"hi"}]}`},
			{"messages tool_result string", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":"application/msword"}`)},
			{"messages plain text document", officeMessagesBody(`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"data:application/msword;base64 是 data URL 的写法"}}`)},
		}},
		{"declarations and keys", []officeDetectCase{
			{"gemini tool enum", `{"contents":[{"parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"convert","parameters":{"type":"OBJECT","properties":{"mimeType":{"type":"STRING","enum":["application/msword","application/pdf","` + officeTestDocx + `"]}}}}]}]}`},
			{"chat tool enum", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"convert","parameters":{"type":"object","properties":{"media_type":{"type":"string","enum":["application/rtf","text/plain"]}}}}}]}`},
			{"responses tool enum", `{"input":"hi","tools":[{"type":"function","name":"convert","parameters":{"type":"object","properties":{"to":{"enum":["application/vnd.ms-excel"]}}}}]}`},
			{"messages tool enum", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"convert","input_schema":{"type":"object","properties":{"to":{"type":"string","enum":["application/msword"]}}}}]}`},
			{"chat response_format enum", `{"messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object","properties":{"mime":{"enum":["application/msword"]}}}}}}`},
			{"gemini schema key is a mime", `{"contents":[{"parts":[{"text":"hi"}]}],"generationConfig":{"responseSchema":{"type":"OBJECT","properties":{"application/msword":{"type":"STRING"}}}}}`},
			{"gemini args key is a mime", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"count","args":{"application/msword":3}}}]}]}`},
			{"part key is a mime", officeGeminiBody(`{"application/msword":"x","text":"hi"}`)},
		}},
		{"tool arguments", []officeDetectCase{
			{"gemini functionCall args filename", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{"filename":"out.docx","content":"..."}}}]}]}`},
			{"gemini functionCall args mimeType", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"convert","args":{"mimeType":"application/msword"}}}]}]}`},
			{"gemini functionResponse response filename", `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"write_file","response":{"filename":"out.docx","ok":true}}}]}]}`},
			{"gemini functionResponse response mimeType", `{"contents":[{"role":"user","parts":[{"function_response":{"name":"stat","response":{"mimeType":"application/msword"}}}]}]}`},
			{"messages tool_use input filename", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"write_file","input":{"filename":"out.docx"}}]}]}`},
			{"messages tool_use input media_type", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"convert","input":{"media_type":"application/msword","source":{"media_type":"application/rtf"}}}]}]}`},
			{"responses annotation filename", `{"input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"见附件","annotations":[{"type":"file_citation","file_id":"file-1","filename":"report.docx","index":3}]}]}]}`},
			{"responses file search result filename", `{"input":[{"type":"file_search_call","id":"fs_1","queries":["q"],"results":[{"file_id":"file-1","filename":"report.docx","text":"...","score":0.9}]}]}`},
		}},
	}
}

// 四种入口形态各自的附件位置，以及同一形态下不算附件的位置。
func TestDetectRequestFeatures_OfficeDocumentByProtocol(t *testing.T) {
	carries, plain := officeProtocolGroups()
	t.Run("carries", func(t *testing.T) { runOfficeDetectGroups(t, true, carries) })
	t.Run("plain", func(t *testing.T) { runOfficeDetectGroups(t, false, plain) })
}

func officeProtocolGroups() (carries, plain []officeDetectGroup) {
	carries = []officeDetectGroup{
		{"gemini", []officeDetectCase{
			{"inlineData", officeGeminiBody(`{"inlineData":{"mimeType":"`+officeTestDocx+`","data":"UEsDBA=="}}`, `{"text":"读一下"}`)},
			{"inline_data", officeGeminiBody(`{"inline_data":{"mime_type":"` + officeTestXlsx + `","data":"UEsDBA=="}}`)},
			{"fileData mimeType", officeGeminiBody(`{"fileData":{"mimeType":"` + officeTestPptx + `","fileUri":"https://files.example/v1/files/abc"}}`)},
			{"fileData fileUri suffix", officeGeminiBody(`{"fileData":{"fileUri":"gs://bucket/reports/Q4.DOCX"}}`)},
			{"file_data file_uri suffix before query", officeGeminiBody(`{"file_data":{"mime_type":"application/octet-stream","file_uri":"https://files.example/a.pptx?alt=media#p2"}}`)},
			{"functionResponse parts", officeGeminiBody(`{"functionResponse":{"name":"read_file","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"` + officeTestDocx + `","data":"UEsDBA=="}}]}}`)},
			{"function_response parts fileData", officeGeminiBody(`{"function_response":{"name":"read_file","response":{"ok":true},"parts":[{"fileData":{"mimeType":"application/vnd.ms-excel","fileUri":"https://files.example/v1/files/abc"}}]}}`)},
			{"later turn", `{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"text":"hello"}]},{"role":"user","parts":[{"inlineData":{"mimeType":"application/rtf","data":"e1xydGY="}}]}]}`},
			{"after text that quotes json", officeGeminiBody(`{"text":"示例：{\"mimeType\":\"image/png\",\"path\":\"C:\\\\tmp\\\\\"}"}`, `{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}`)},
			{"after text ending in a backslash", officeGeminiBody(`{"text":"C:\\tmp\\"}`, `{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}`)},
			{"count tokens wrapper", `{"generateContentRequest":{"model":"models/gemini-2.5-pro","contents":[{"parts":[{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}]}]}}`},
			{"request wrapper", `{"model":"gemini-2.5-pro","request":{"contents":[{"parts":[{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}]}]}}`},
			// 查询串里每个参数的值都看：从链接上分不出返回的是文档还是它的衍生物。
			{"fileUri names the document in a pdf export", officeGeminiBody(`{"fileData":{"fileUri":"https://files.example/export.pdf?source=a.docx"}}`)},
		}},
		{"chat", []officeDetectCase{
			{"file data url", officeChatBody(`{"type":"file","file":{"filename":"report.bin","file_data":"data:` + officeTestDocx + `;base64,UEsDBA=="}}`)},
			{"file filename", officeChatBody(`{"type":"file","file":{"filename":"report.docx","file_data":"UEsDBA=="}}`)},
			{"file filename with file_id", officeChatBody(`{"type":"file","file":{"file_id":"file-abc","filename":"plan.pptx"}}`)},
			{"input_file object", officeChatBody(`{"type":"input_file","input_file":{"filename":"a.xls","file_data":"0M8R4A=="}}`)},
			{"image_url data url", officeChatBody(`{"type":"image_url","image_url":{"url":"data:` + officeTestXlsx + `;base64,UEsDBA=="}}`)},
			{"image_url string data url", officeChatBody(`{"type":"image_url","image_url":"data:application/msword;base64,0M8R4A=="}`)},
			{"image_url link suffix", officeChatBody(`{"type":"image_url","image_url":{"url":"https://files.example/a.docx"}}`)},
			{"single part object", `{"messages":[{"role":"user","content":{"type":"file","file":{"filename":"a.docx","file_data":"UEsDBA=="}}}]}`},
			// 同上：查询串的参数值里有文件名。
			{"image link", officeChatBody(`{"type":"image_url","image_url":{"url":"https://files.example/docx/cover.png?from=a.docx&v=2"}}`)},
		}},
		{"responses", []officeDetectCase{
			{"input_file filename", officeResponsesBody(`{"type":"input_file","filename":"Q4 报表.XLSX","file_data":"UEsDBA=="}`)},
			{"input_file file_data", officeResponsesBody(`{"type":"input_file","file_data":"data:` + officeTestDocx + `;base64,UEsDBA=="}`)},
			{"input_file file_url", officeResponsesBody(`{"type":"input_file","file_url":"https://files.example/docs/plan.pptx"}`)},
			{"input_file file_url with signature", officeResponsesBody(`{"type":"input_file","file_url":"https://bucket.example/a.docx?X-Signature=abc.def&X-Expires=600"}`)},
			{"input_file file_url download query", officeResponsesBody(`{"type":"input_file","file_url":"https://files.example/download?file=a.docx"}`)},
			{"input_image data url", officeResponsesBody(`{"type":"input_image","image_url":"data:application/msword;base64,0M8R4A=="}`)},
			{"item without message wrapper", `{"input":[{"role":"user","content":[{"type":"input_file","filename":"a.docx","file_id":"file-1"}]}]}`},
			{"tool output parts", `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_file","filename":"a.rtf","file_data":"e1xydGY="}]}]}`},
		}},
		{"messages", []officeDetectCase{
			{"document media_type", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"` + officeTestXlsx + `","data":"UEsDBA=="}}`)},
			{"image media_type", officeMessagesBody(`{"type":"image","source":{"type":"base64","media_type":"application/msword","data":"0M8R4A=="}}`)},
			{"document data is a data url", officeMessagesBody(`{"type":"document","source":{"type":"base64","data":"data:` + officeTestDocx + `;base64,UEsDBA=="}}`)},
			{"document url suffix", officeMessagesBody(`{"type":"document","source":{"type":"url","url":"https://files.example/a.docx"}}`)},
			{"after a tool_use with quoted arguments", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"run","input":{"cmd":"echo \"a.docx\" \\\\"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"\"a.docx\" \\"},{"type":"document","source":{"type":"base64","media_type":"application/msword","data":"0M8R4A=="}}]}]}`},
			{"tool_result document", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"done"},{"type":"document","source":{"type":"base64","media_type":"` + officeTestDocx + `","data":"UEsDBA=="}}]}`)},
			{"content document image", officeMessagesBody(`{"type":"document","source":{"type":"content","content":[{"type":"text","text":"p1"},{"type":"image","source":{"type":"base64","media_type":"application/vnd.ms-powerpoint","data":"0M8R4A=="}}]}}`)},
			{"later turn", `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"hello"}]},{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/rtf","data":"e1xydGY="}}]}]}`},
			// document 块的 title 是文件名。类型写的是 PDF、名字是 .docx 的，按名字算。
			{"pdf document titled like a file", officeMessagesBody(`{"type":"document","title":"a.docx","context":"converted from a.docx","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}`)},
		}},
	}
	plain = []officeDetectGroup{
		{"gemini", []officeDetectCase{
			{"pdf inlineData", officeGeminiBody(`{"inlineData":{"mimeType":"application/pdf","data":"JVBERg==","displayName":"notes.docx.pdf"}}`)},
			{"pdf fileData", officeGeminiBody(`{"fileData":{"mimeType":"application/pdf","fileUri":"https://files.example/v1/files/abc"}}`)},
			{"octet-stream without a name", officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"UEsDBA=="}}`)},
			{"image and text", officeGeminiBody(`{"inlineData":{"mimeType":"image/png","data":"iVBORw=="}}`, `{"text":"把它存成 a.docx，类型 application/msword"}`)},
			{"code execution", officeGeminiBody(`{"executableCode":{"language":"PYTHON","code":"open('a.docx')"}}`, `{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"a.docx"}}`)},
			{"functionResponse parts with an image", officeGeminiBody(`{"functionResponse":{"name":"render","response":{"filename":"a.docx"},"parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw=="}}]}}`)},
			{"function name looks like a file", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"export.docx","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"export.docx","response":{"ok":true}}}]}]}`},
			{"functionResponse fields outside parts", officeGeminiBody(`{"functionResponse":{"name":"stat","filename":"a.docx","mimeType":"application/msword","response":{"ok":true},"parts":[{"text":"a.docx"}]}}`)},
		}},
		{"chat", []officeDetectCase{
			{"pdf file", officeChatBody(`{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERg=="}}`)},
			{"file by id only", officeChatBody(`{"type":"file","file":{"file_id":"file-abc"}}`)},
			{"png image_url", officeChatBody(`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw==","detail":"high"}}`)},
			{"audio", officeChatBody(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}`)},
			{"speaker name looks like a file", `{"messages":[{"role":"user","name":"report.docx","content":[{"type":"text","text":"hi"}]}]}`},
			{"tool call arguments", `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"write_file","arguments":"{\"filename\":\"out.docx\"}"}}]},{"role":"tool","tool_call_id":"c1","content":"{\"filename\":\"out.docx\",\"mimeType\":\"application/msword\"}"}]}`},
			{"tool call object arguments", `{"messages":[{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"write_file","arguments":{"filename":"out.docx","mime_type":"application/msword"}}}]}]}`},
		}},
		{"responses", []officeDetectCase{
			{"pdf input_file", officeResponsesBody(`{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERg=="}`)},
			{"input_file by id only", officeResponsesBody(`{"type":"input_file","file_id":"file-abc"}`)},
			{"png input_image", officeResponsesBody(`{"type":"input_image","image_url":"data:image/png;base64,iVBORw=="}`)},
			{"function call", `{"input":[{"type":"function_call","call_id":"c1","name":"write_file","arguments":"{\"filename\":\"out.docx\"}"},{"type":"function_call_output","call_id":"c1","output":"{\"filename\":\"out.docx\"}"}]}`},
			{"function named like a file", `{"input":[{"type":"function_call","call_id":"c1","name":"export.docx","arguments":"{}"}]}`},
			{"web search call", `{"input":[{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"open_page","url":"https://files.example/a.docx"}}]}`},
			{"tool output image", `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"a.docx"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw=="}]}]}`},
		}},
		{"messages", []officeDetectCase{
			{"pdf document", officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}}`)},
			{"png image", officeMessagesBody(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw=="}}`)},
			{"file upload by id", officeMessagesBody(`{"type":"container_upload","file_id":"file_011"}`)},
			{"search result", officeMessagesBody(`{"type":"search_result","source":"https://files.example/a.docx","title":"a.docx","content":[{"type":"text","text":"..."}]}`)},
			{"web search tool result", `{"messages":[{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"s1","content":[{"type":"web_search_result","url":"https://files.example/a.docx","title":"a.docx","encrypted_content":"abc"}]}]}]}`},
			{"tool named like a file", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"export.docx","input":{}}]}]}`},
			{"tool_result text", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"wrote out.docx (application/msword)"}]}`)},
		}},
	}
	return carries, plain
}

// 同一份请求体换一种合法的 JSON 写法，结论不变：键的顺序打乱、分隔符两边加空白、
// 所有字符串（键和值）逐字符写成 \uXXXX。
func TestDetectRequestFeatures_OfficeDocumentIgnoresEncoding(t *testing.T) {
	carries, plain := officeProtocolGroups()
	keyCarries, keyPlain := officeKeyCaseGroups()
	for _, set := range []struct {
		want   bool
		groups []officeDetectGroup
	}{
		{true, officeMissedGroups()},
		{true, carries},
		{true, keyCarries},
		{false, officeMistakenGroups()},
		{false, plain},
		{false, keyPlain},
	} {
		for _, group := range set.groups {
			for _, tc := range group.cases {
				var decoded any
				decoder := json.NewDecoder(strings.NewReader(tc.body))
				decoder.UseNumber()
				require.NoError(t, decoder.Decode(&decoded), tc.body)

				var indented bytes.Buffer
				require.NoError(t, json.Indent(&indented, []byte(tc.body), "", "\t"))
				var escaped strings.Builder
				writeOfficeEscapedJSON(&escaped, decoded)
				require.True(t, json.Valid([]byte(escaped.String())), escaped.String())

				for _, body := range []string{indented.String(), escaped.String()} {
					features := DetectRequestFeatures([]byte(body))
					if set.want {
						require.Equal(t, []string{RequestFeatureOfficeDocument}, features, "%s / %s\n%s", group.name, tc.name, body)
					} else {
						require.Empty(t, features, "%s / %s\n%s", group.name, tc.name, body)
					}
				}
			}
		}
	}
}

func writeOfficeEscapedJSON(out *strings.Builder, value any) {
	writeString := func(s string) {
		out.WriteByte('"')
		for _, unit := range utf16.Encode([]rune(s)) {
			fmt.Fprintf(out, `\u%04X`, unit)
		}
		out.WriteByte('"')
	}
	switch v := value.(type) {
	case map[string]any:
		out.WriteString("{ ")
		first := true
		for key, member := range v {
			if !first {
				out.WriteString(" ,\n")
			}
			first = false
			writeString(key)
			out.WriteString(" :\t")
			writeOfficeEscapedJSON(out, member)
		}
		out.WriteString(" }")
	case []any:
		out.WriteString("[ ")
		for index, element := range v {
			if index > 0 {
				out.WriteString(" , ")
			}
			writeOfficeEscapedJSON(out, element)
		}
		out.WriteString(" ]")
	case string:
		writeString(v)
	case json.Number:
		out.WriteString(v.String())
	case bool:
		out.WriteString(strconv.FormatBool(v))
	default:
		out.WriteString("null")
	}
}

// 字符串在哪里结束，逐字节走与跳着找两种做法必须一致。
func TestRequestFeatureScanner_StringEnd(t *testing.T) {
	reference := func(body []byte) int {
		for i := 1; i < len(body); i++ {
			switch body[i] {
			case '\\':
				i++
			case '"':
				return i
			}
		}
		return -1
	}
	rng := rand.New(rand.NewSource(20261229))
	alphabet := []byte{'\\', '\\', '"', 'a', 'a', 'a'}
	for n := 0; n < 20000; n++ {
		body := make([]byte, 1+rng.Intn(400))
		body[0] = '"'
		// 一部分样本里转义稀疏，一部分密集，两条路径都要走到。
		sparse := rng.Intn(2) == 0
		for i := 1; i < len(body); i++ {
			if sparse && rng.Intn(40) != 0 {
				body[i] = 'a'
			} else {
				body[i] = alphabet[rng.Intn(len(alphabet))]
			}
		}
		scanner := requestFeatureScanner{body: body, linkParameters: requestFeatureMaxLinkParameters}
		require.Equal(t, reference(body), scanner.stringEnd(0), "%q", body)
	}
}

// requestFeatureOfficeMediaTypes 和它旁边的前缀表认哪些类型，在这里逐个钉住。
func TestDetectRequestFeatures_OfficeMediaTypes(t *testing.T) {
	office, other := officeMediaTypeCases()
	for _, shape := range officeMediaTypeShapes() {
		t.Run(shape.name, func(t *testing.T) {
			for _, mime := range office {
				require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(shape.body(mime))), mime)
			}
			for _, mime := range other {
				require.Empty(t, DetectRequestFeatures([]byte(shape.body(mime))), mime)
			}
		})
	}
}

// officeMediaTypeCases 里的值直接写进 JSON 字符串，所以可以带转义。
func officeMediaTypeCases() (office, other []string) {
	office = []string{
		// IANA 登记的类型。
		"application/msword",
		"application/rtf",
		"text/rtf",
		"application/vnd.ms-excel",
		"application/vnd.ms-excel.sheet.macroEnabled.12",
		"application/vnd.ms-excel.sheet.binary.macroEnabled.12",
		"application/vnd.ms-excel.template.macroEnabled.12",
		"application/vnd.ms-excel.addin.macroEnabled.12",
		"application/vnd.ms-powerpoint",
		"application/vnd.ms-powerpoint.presentation.macroEnabled.12",
		"application/vnd.ms-powerpoint.slideshow.macroEnabled.12",
		"application/vnd.ms-powerpoint.template.macroEnabled.12",
		"application/vnd.ms-word.document.macroEnabled.12",
		"application/vnd.ms-word.template.macroEnabled.12",
		officeTestDocx,
		officeTestXlsx,
		officeTestPptx,
		"application/vnd.openxmlformats-officedocument.wordprocessingml.template",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.template",
		"application/vnd.openxmlformats-officedocument.presentationml.template",
		"application/vnd.openxmlformats-officedocument.presentationml.slideshow",
		"application/vnd.oasis.opendocument.text",
		"application/vnd.oasis.opendocument.spreadsheet",
		"application/vnd.oasis.opendocument.presentation",
		"application/vnd.oasis.opendocument.text-template",
		// 未登记但常见的别名。
		"application/x-msword",
		"application/vnd.ms-word",
		"application/msword-template",
		"application/msexcel",
		"application/x-msexcel",
		"application/powerpoint",
		"application/mspowerpoint",
		"application/x-mspowerpoint",
		"application/x-vnd.oasis.opendocument.spreadsheet",
		// 其他流传的写法。text/richtext 登记的是另一种格式（.rtx），但常被拿来标 RTF。
		"application/x-rtf",
		"text/richtext",
		"application/excel",
		"application/x-excel",
		"application/doc",
		// 类型探测库对分不出具体是哪一种的 Office 文档给的类型。
		"application/vnd.ms-office",
		"application/x-tika-msoffice",
		"application/x-tika-ooxml",
		"application/x-ole-storage",
		// WPS Office 的一族。
		"application/wps-office.docx",
		"application/wps-office.xlsx",
		"application/wps-office.pptx",
		"application/wps-office.doc",
		"application/wps-office.wps",
		"application/wps-office.et",
		"application/wps-office.dps",
		"Application/WPS-Office.XLS",
		"application/x-ole-storage; charset=binary",
		// 大小写、参数与两侧空白不影响判定。
		"APPLICATION/VND.MS-EXCEL.SHEET.MACROENABLED.12",
		"application/msword; charset=binary",
		"application/msword;charset=binary",
		`\tapplication/rtf `,
	}
	other = []string{
		"",
		"application/pdf",
		"application/json",
		"application/octet-stream",
		"application/zip",
		"text/plain",
		"text/csv",
		"image/png",
		"application/rtf+xml",
		"application/mswordx",
		"application/x-mswrite",
		"application/vnd.ms-works",
		"application/vnd.ms-excelx",
		"application/vnd.ms-outlook",
		"application/vnd.ms-officetheme",
		"application/vnd.openxmlformats-officedocument.",
		"application/vnd.openxmlformats-package.relationships+xml",
		"application/msword is a media type",
		"x-application/msword",
		"application/ msword",
		// 新加的类型只认整个相等，或一族的前缀后面还有子类型。
		"application/wps-office",
		"application/wps-office.",
		"application/wps-officex.docx",
		"application/x-wps-office.docx",
		"application/wps-office.docx/x",
		"application/vnd.ms-office.",
		"application/vnd.ms-officex",
		"application/x-tika-msoffice-embedded",
		"application/x-tika",
		"application/x-ole",
		"application/x-rtfd",
		"text/richtext+xml",
		"text/x-richtext",
		"application/excelx",
		"application/docs",
		"text/doc",
	}
	return office, other
}

type officeMediaTypeShape struct {
	name string
	body func(mime string) string
}

func officeMediaTypeShapes() []officeMediaTypeShape {
	return []officeMediaTypeShape{
		{"gemini mimeType", func(mime string) string {
			return officeGeminiBody(`{"inlineData":{"mimeType":"` + mime + `","data":"AAAA"}}`)
		}},
		{"messages media_type", func(mime string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"` + mime + `","data":"AAAA"}}`)
		}},
		{"responses data url", func(mime string) string {
			return officeResponsesBody(`{"type":"input_file","file_data":"data:` + mime + `;base64,AAAA"}`)
		}},
	}
}

func officeFileNameBody(name string) string {
	return officeResponsesBody(`{"type":"input_file","filename":"` + name + `","file_id":"file-1"}`)
}

// officeFileNameCases 里的值直接写进 JSON 字符串，所以可以带转义。
func officeFileNameCases() (office, other []string) {
	office = []string{
		"a.doc", "a.docx", "a.docm", "a.dotx", "a.dotm",
		"a.xls", "a.xlsx", "a.xlsm", "a.xlsb", "a.xlt", "a.xltx", "a.xltm",
		"a.ppt", "a.pptx", "a.pptm", "a.pps", "a.ppsx", "a.ppsm", "a.potx", "a.potm",
		"a.odt", "a.ods", "a.odp", "a.ott", "a.ots", "a.otp",
		"a.rtf",
		"Q4 报表.XLSX", `C:\\Users\\me\\Desktop\\plan.Pptx`, "dir/sub/a.tar.docx", ` a.docx\t`,
		"a.xla", "a.xlam", "a.ppam", "a.sldx", "a.sldm",
		"a.fodt", "a.fods", "a.fodp",
		"a.wps", "a.et", "a.dps", "预算.ET", "A.Wps",
		// 结尾的点和空格、两头的引号不算文件名的一部分。
		"a.docx.", "a.docx...", "a.docx. ", "a.docx . .", ` a.xlsx.\t`, `a.docx.\u00a0`,
		`\"a.docx\"`, "'a.docx'", `\"a.docx`, `a.docx\"`, ` \"a.docx\". `, `'\"a.pptx.\"'`, `\"dir/a b.rtf\" `,
	}
	other = []string{
		"", "docx", "a.pdf", "a.docx.pdf", "a.docxx", "a.txt", "a.csv", "a.md", "a.zip",
		"a.dot", // 也是 Graphviz 的扩展名
		"a.pot", // 也是 gettext 模板的扩展名
		"a.docx/", "a.docx (1)", "a.",
		"a.xl", "a.xlax", "a.sld", "a.fodg", "a.fod", "a.etc", "a.e", "a.wpsx", "a.dp", "et", ".", "...", `\"\"`, "'.'",
		"a.dot.", `\"a.pot\"`, `\"a.pdf\"`, "a.docx.pdf.", `a.docx\".pdf`, "a.docx.'pdf'", `a.docx\\`, "a.docx,", "a.docx;", "a.docx:",
	}
	return office, other
}

func TestDetectRequestFeatures_OfficeFileNames(t *testing.T) {
	office, other := officeFileNameCases()
	for _, name := range office {
		require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(officeFileNameBody(name))), name)
	}
	for _, name := range other {
		require.Empty(t, DetectRequestFeatures([]byte(officeFileNameBody(name))), name)
	}

	longName := strings.Repeat("长", 2000) + ".docx"
	require.Empty(t, DetectRequestFeatures([]byte(officeResponsesBody(`{"type":"input_file","filename":"`+longName+`","file_id":"file-1"}`))),
		"超过长度上限的文件名不解码")
	longURL := "https://files.example/a.docx?sig=" + strings.Repeat("s", 9000)
	require.Equal(t, []string{RequestFeatureOfficeDocument},
		DetectRequestFeatures([]byte(officeResponsesBody(`{"type":"input_file","file_url":"`+longURL+`"}`))),
		"链接的路径落在上限以内就够了")
}

// 识别不校验请求体，也不让请求失败：读到不成 JSON 的地方就停，只报在那之前已经认出的附件。
func TestDetectRequestFeatures_MalformedBody(t *testing.T) {
	nothing, document := officeMalformedBodies()
	for name, body := range nothing {
		t.Run(name, func(t *testing.T) {
			require.Nil(t, DetectRequestFeatures([]byte(body)))
		})
	}
	for name, body := range document {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(body)))
		})
	}

	// 嵌套深度有上限，超过后不再往里看，也不会把栈耗尽。
	require.Nil(t, DetectRequestFeatures([]byte(officeNestedBody(200))))
	require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(officeNestedBody(8))))
	require.Nil(t, DetectRequestFeatures([]byte(strings.Repeat(`{"request":`, 100000)+`{}`+strings.Repeat(`}`, 100000))))
}

// officeNestedBody 把一个带 Office 文件名的内容块套在 levels 层 content 里。
func officeNestedBody(levels int) string {
	return `{"input":[` + strings.Repeat(`{"content":[`, levels) + `{"type":"input_file","filename":"a.docx"}` + strings.Repeat(`]}`, levels) + `]}`
}

// officeMalformedBodies 返回不成 JSON 或写法少见的请求体：nothing 里的不报特征，
// document 里的在出问题的地方之前已经带了一份 Office 文档。
func officeMalformedBodies() (nothing, document map[string]string) {
	docPart := `{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}`
	nothing = map[string]string{
		"empty":                      ``,
		"blank":                      " \n\t",
		"null":                       `null`,
		"array":                      `[` + officeGeminiBody(docPart) + `]`,
		"string":                     `"application/msword"`,
		"not json":                   `mimeType=application/msword`,
		"cut inside the mime":        `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/vnd.openxmlformats-officedocument.`,
		"cut before the mime":        `{"contents":[{"parts":[{"inlineData":{"mimeType":`,
		"broken before the document": `{"model":"m",,"contents":[{"parts":[` + docPart + `]}]}`,
		"unterminated string before": `{"model":"m,"contents":[{"parts":[` + docPart + `]}]}`,
		"missing colon":              `{"contents" [{"parts":[` + docPart + `]}]}`,
		"contents is a string":       `{"contents":"` + strings.ReplaceAll(docPart, `"`, `\"`) + `"}`,
	}
	document = map[string]string{
		"cut after the mime":           `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/msword","data":"0M8R4A`,
		"broken after the document":    `{"contents":[{"parts":[` + docPart + `]}],,"generationConfig":}`,
		"trailing bytes":               officeGeminiBody(docPart) + `}}]garbage`,
		"leading whitespace":           "\r\n  " + officeGeminiBody(docPart),
		"repeated key, document last":  `{"contents":[{"parts":[{"text":"hi"}]}],"contents":[{"parts":[` + docPart + `]}]}`,
		"repeated key, document first": `{"contents":[{"parts":[` + docPart + `]}],"contents":[{"parts":[{"text":"hi"}]}]}`,
		"lenient skipped field":        `{"tools":[{"a":}],"contents":[{"parts":[` + docPart + `]}]}`,
	}
	return nothing, document
}

// 入口允许几十 MiB 的请求体。识别只能顺着读一遍：不整体反序列化，也不把附件数据复制出来。
func TestDetectRequestFeatures_LargeBody(t *testing.T) {
	const size = 24 << 20
	for _, tc := range officeLargeBodyCases(size) {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body())
			require.Greater(t, len(body), size-1024)

			var before, after runtime.MemStats
			var features []string
			fastest := time.Duration(0)
			runtime.ReadMemStats(&before)
			for run := 0; run < 5; run++ {
				started := time.Now()
				features = DetectRequestFeatures(body)
				if elapsed := time.Since(started); run == 0 || elapsed < fastest {
					fastest = elapsed
				}
			}
			runtime.ReadMemStats(&after)
			allocated := (after.TotalAlloc - before.TotalAlloc) / 5
			t.Logf("%d bytes: fastest of 5 runs %s, %d bytes allocated per run", len(body), fastest, allocated)

			if tc.want {
				require.Equal(t, []string{RequestFeatureOfficeDocument}, features)
			} else {
				require.Empty(t, features)
			}
			// 一份请求体副本就是 24 MiB：分配量远小于它，说明没有复制。耗时上限放得很宽，只防退化成平方。
			require.Less(t, allocated, uint64(len(body)/16))
			require.Less(t, fastest, 2*time.Second)
		})
	}
}

type officeLargeBodyCase struct {
	name string
	body func() string
	want bool
}

// officeLargeBodyCases 返回各种把请求体撑大的写法，size 是填充内容的字节数。
func officeLargeBodyCases(size int) []officeLargeBodyCase {
	fill := func(unit string) string { return strings.Repeat(unit, size/len(unit)) }
	docPart := `{"inlineData":{"mimeType":"` + officeTestDocx + `","data":"UEsDBA=="}}`
	// Base64 的字符集包含字母和斜杠，附件数据里可能恰好出现这些字样。
	base64Block := func() string { return fill("QUJDapplication/mswordRC9hfilenameQQ") }

	return []officeLargeBodyCase{
		{"one large attachment, document last", func() string {
			return `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + base64Block() + `"}},` + docPart + `]}]}`
		}, true},
		{"one large attachment, no document", func() string {
			return `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + base64Block() + `"}},{"text":"听一下"}]}]}`
		}, false},
		{"chat data url, no document", func() string {
			return `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + base64Block() + `"}},{"type":"text","text":"看一下"}]}]}`
		}, false},
		{"responses file_data, document last", func() string {
			return `{"input":[{"role":"user","content":[{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,` + base64Block() + `"},{"type":"input_file","filename":"b.docx","file_data":"UEsDBA=="}]}]}`
		}, true},
		{"messages data, no document", func() string {
			return `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + base64Block() + `"}}]}]}`
		}, false},
		{"text full of escaped quotes", func() string {
			return `{"contents":[{"role":"user","parts":[{"text":"` + fill(`{\"filename\":\"a.docx\",\"mimeType\":\"application/msword\"} `) + `"}]}]}`
		}, false},
		{"text of nothing but escaped quotes", func() string {
			return `{"contents":[{"role":"user","parts":[{"text":"` + fill(`\"`) + `"}]}]}`
		}, false},
		{"many small attachments, document last", func() string {
			return `{"contents":[{"role":"user","parts":[` + fill(`{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="}},`) + docPart + `]}]}`
		}, true},
		{"large tool declarations", func() string {
			return `{"tools":[{"functionDeclarations":[` + fill(`{"name":"convert","parameters":{"type":"OBJECT","properties":{"mimeType":{"type":"STRING","enum":["application/pdf"]},"file":{"type":"STRING"}}}},`) + `{"name":"noop"}]}],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		}, false},
		{"large skipped array of numbers", func() string {
			return `{"metadata":{"embedding":[` + fill("0.125,") + `0]},"contents":[{"role":"user","parts":[` + docPart + `]}]}`
		}, true},
		// 下面几种请求体里的每个字符串都要做内容嗅探，其中压缩包还要解开头一段看第一个条目。
		{"many zip attachments, none a document", func() string {
			jar := officeStdBase64(officePayloadFixtureNamed("jar").content)
			return `{"contents":[{"role":"user","parts":[` + fill(`{"inlineData":{"mimeType":"application/zip","data":"`+jar+`"}},`) + `{"text":"解压看看"}]}]}`
		}, false},
		{"many zip attachments, document last", func() string {
			jar := strings.ReplaceAll("data:application/zip;base64,"+officeStdBase64(officePayloadFixtureNamed("jar").content), "/", `\/`)
			docx := officeStdBase64(officePayloadFixtureNamed("xlsx written by openpyxl").content)
			return `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[` + fill(`{"type":"resource","resource":{"blob":"`+jar+`"}},`) + `{"type":"resource","resource":{"blob":"` + docx + `"}}]}]}]}`
		}, true},
		{"many short strings that pass the first check", func() string {
			return `{"messages":[{"role":"user","content":[` + fill(`{"type":"text","text":"explain the \"data\" in Use case 0\n"},`) + `{"type":"text","text":"done"}]}]}`
		}, false},
		{"skipped strings beyond the depth limit", func() string {
			return `{"input":[` + strings.Repeat(`{"content":[`, 40) + fill(`{"type":"input_text","text":"e1xy is not a document, 0M8R neither"},`) + `{"type":"input_text","text":"done"}` + strings.Repeat(`]}`, 40) + `]}`
		}, false},
	}
}
