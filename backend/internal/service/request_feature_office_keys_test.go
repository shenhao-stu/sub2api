//go:build unit

package service

import (
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 键名不分 ASCII 字母的大小写：网关做协议转换时用 encoding/json 解请求体，它匹配结构体字段
// 不分大小写，InlineData、File_Data、Messages 到了上游一样是附件。
//
// 这张表里附件的数据都是 AAAA，内容嗅探认不出来，认得出只能靠键名。
func TestDetectRequestFeatures_OfficeKeyCase(t *testing.T) {
	carries, plain := officeKeyCaseGroups()
	t.Run("carries", func(t *testing.T) { runOfficeDetectGroups(t, true, carries) })
	t.Run("plain", func(t *testing.T) { runOfficeDetectGroups(t, false, plain) })
}

func officeKeyCaseGroups() (carries, plain []officeDetectGroup) {
	const doc = `{"InlineData":{"MimeType":"application/msword","Data":"AAAA"}}`
	carries = []officeDetectGroup{
		{"gemini", []officeDetectCase{
			{"capitalised", `{"Contents":[{"Role":"user","Parts":[` + doc + `]}]}`},
			{"upper snake", `{"CONTENTS":[{"PARTS":[{"INLINE_DATA":{"MIME_TYPE":"` + officeTestXlsx + `","DATA":"AAAA"}}]}]}`},
			{"all lower", `{"contents":[{"parts":[{"inlinedata":{"mimetype":"application/octet-stream","data":"AAAA","displayname":"a.xlsx"}}]}]}`},
			{"FileData FileUri", officeGeminiBody(`{"FileData":{"MimeType":"application/octet-stream","FileUri":"gs://bucket/reports/Q4.docx"}}`)},
			{"File_Data File_Uri", officeGeminiBody(`{"File_Data":{"File_Uri":"https://files.example/a.pptx"}}`)},
			{"Display_Name", officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"AAAA","Display_Name":"plan.pptx"}}`)},
			{"SystemInstruction", `{"SystemInstruction":{"Parts":[` + doc + `]},"contents":[{"parts":[{"text":"hi"}]}]}`},
			{"System_Instruction", `{"System_Instruction":{"Parts":[` + doc + `]}}`},
			{"FunctionResponse Parts", officeGeminiBody(`{"FunctionResponse":{"Name":"read_file","Response":{"ok":true},"Parts":[` + doc + `]}}`)},
			{"Function_Response PARTS", officeGeminiBody(`{"Function_Response":{"PARTS":[` + doc + `]}}`)},
			{"Request wrapper", `{"Model":"gemini-2.5-pro","Request":{"Contents":[{"Parts":[` + doc + `]}]}}`},
			{"GenerateContentRequest wrapper", `{"GenerateContentRequest":{"Contents":[{"Parts":[` + doc + `]}]}}`},
			{"Generate_Content_Request wrapper", `{"GENERATE_CONTENT_REQUEST":{"contents":[{"parts":[` + doc + `]}]}}`},
			{"Requests wrapper", `{"Requests":[{"Request":{"Contents":[{"Parts":[` + doc + `]}]}}]}`},
			{"escaped capital", `{"\u0043ontents":[{"\u0050arts":[{"\u0049nlineData":{"\u004dimeType":"application/msword","data":"AAAA"}}]}]}`},
		}},
		{"chat", []officeDetectCase{
			{"capitalised", `{"Model":"gpt-5","Messages":[{"Role":"user","Content":[{"Type":"file","File":{"Filename":"report.docx","File_Data":"AAAA"}}]}]}`},
			{"upper", `{"MESSAGES":[{"CONTENT":[{"TYPE":"file","FILE":{"FILE_NAME":"a.xls","FILE_ID":"file-1"}}]}]}`},
			{"File_Data data url", officeChatBody(`{"type":"file","File":{"File_Data":"data:application/msword;base64,AAAA"}}`)},
			{"FileName", officeChatBody(`{"type":"file","file":{"FileName":"a.pptx","file_id":"file-1"}}`)},
			{"Name in a file object", officeChatBody(`{"type":"file","file":{"Name":"a.docx","file_id":"file-1"}}`)},
			{"Input_File object", officeChatBody(`{"type":"input_file","Input_File":{"Filename":"a.xls"}}`)},
			{"Image_Url Url", officeChatBody(`{"type":"image_url","Image_Url":{"Url":"https://files.example/a.docx"}}`)},
			{"IMAGE_URL string", officeChatBody(`{"type":"image_url","IMAGE_URL":"data:application/msword;base64,AAAA"}`)},
			{"single part object", `{"Messages":[{"Content":{"Type":"file","File":{"Filename":"a.docx"}}}]}`},
		}},
		{"responses", []officeDetectCase{
			{"capitalised", `{"Model":"gpt-5","Input":[{"Type":"message","Role":"user","Content":[{"Type":"input_file","Filename":"a.docx","File_Id":"file-1"}]}]}`},
			{"upper", `{"INPUT":[{"CONTENT":[{"TYPE":"input_file","FILENAME":"Q4.XLSX"}]}]}`},
			{"File_Url", officeResponsesBody(`{"type":"input_file","File_Url":"https://files.example/docs/plan.pptx"}`)},
			{"FILE_DATA data url", officeResponsesBody(`{"type":"input_file","FILE_DATA":"data:application/vnd.ms-excel;base64,AAAA"}`)},
			{"Image_Url", officeResponsesBody(`{"type":"input_image","Image_Url":"data:application/msword;base64,AAAA"}`)},
			{"Name on an input_file", officeResponsesBody(`{"Type":"input_file","Name":"a.xlsx","File_ID":"file-1"}`)},
			{"Name beside File_Id only", officeResponsesBody(`{"Name":"a.xlsx","File_Id":"file-1"}`)},
			{"tool Output parts", `{"input":[{"type":"function_call_output","call_id":"c1","Output":[{"type":"input_file","FileName":"a.rtf"}]}]}`},
		}},
		{"messages", []officeDetectCase{
			{"capitalised", `{"Model":"claude-sonnet-4-5","Messages":[{"Role":"user","Content":[{"Type":"document","Source":{"Type":"base64","Media_Type":"application/msword","Data":"AAAA"}}]}]}`},
			{"upper", `{"MESSAGES":[{"CONTENT":[{"TYPE":"document","SOURCE":{"MEDIA_TYPE":"` + officeTestDocx + `","DATA":"AAAA"}}]}]}`},
			{"Source Url", officeMessagesBody(`{"type":"document","Source":{"Type":"url","URL":"https://files.example/a.docx"}}`)},
			{"Source Data is a data url", officeMessagesBody(`{"type":"document","Source":{"Data":"data:application/msword;base64,AAAA","TYPE":"base64"}}`)},
			{"Name on a document", officeMessagesBody(`{"Type":"document","Name":"a.docx","Source":{"Type":"base64","Media_Type":"application/octet-stream","Data":"AAAA"}}`)},
			{"tool_result Content", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","Content":[{"type":"document","Source":{"Media_Type":"application/rtf","Data":"AAAA"}}]}`)},
			// 不分大小写的是键名，type 的值要一字不差：写成 TEXT 的不是纯文本文档，data 里的 data URL 照算。
			{"Source type value in another case", officeMessagesBody(`{"type":"document","source":{"type":"TEXT","data":"data:application/msword;base64,AAAA"}}`)},
			{"Source Content", officeMessagesBody(`{"type":"document","Source":{"Type":"content","Content":[{"type":"image","Source":{"Media_Type":"application/vnd.ms-powerpoint","Data":"AAAA"}}]}}`)},
		}},
	}
	plain = []officeDetectGroup{
		// 大小写变了，不算附件的位置还是不算。
		{"mentions", []officeDetectCase{
			{"gemini text", `{"Contents":[{"Parts":[{"Text":"application/msword 和 a.docx"}]}]}`},
			{"gemini tool declaration", `{"Contents":[{"Parts":[{"Text":"hi"}]}],"Tools":[{"FunctionDeclarations":[{"Name":"convert","Parameters":{"Type":"OBJECT","Properties":{"MimeType":{"Type":"STRING","Enum":["application/msword"]},"Filename":{"Type":"STRING"}}}}]}]}`},
			{"gemini FunctionCall args", `{"Contents":[{"Role":"model","Parts":[{"FunctionCall":{"Name":"write_file","Args":{"Filename":"out.docx","MimeType":"application/msword","InlineData":{"MimeType":"application/msword"}}}}]}]}`},
			{"gemini FunctionResponse response", `{"Contents":[{"Parts":[{"FunctionResponse":{"Name":"stat","Filename":"a.docx","MimeType":"application/msword","Response":{"Filename":"out.docx","MimeType":"application/msword"}}}]}]}`},
			{"chat speaker Name", `{"Messages":[{"Role":"user","Name":"report.docx","Content":[{"Type":"text","Text":"hi"}]}]}`},
			{"chat Tool_Calls", `{"Messages":[{"Role":"assistant","Tool_Calls":[{"Id":"c1","Type":"function","Function":{"Name":"write_file","Arguments":{"Filename":"out.docx","Mime_Type":"application/msword"}}}]}]}`},
			{"chat Tools", `{"Messages":[{"Role":"user","Content":"hi"}],"Tools":[{"Type":"function","Function":{"Name":"convert","Parameters":{"Properties":{"Media_Type":{"Enum":["application/rtf"]}}}}}]}`},
			{"responses function call", `{"Input":[{"Type":"function_call","Name":"export.docx","Arguments":"{\"Filename\":\"out.docx\"}"},{"Type":"function_call_output","Output":"{\"Filename\":\"out.docx\"}"}]}`},
			{"responses annotations", `{"Input":[{"Role":"assistant","Content":[{"Type":"output_text","Text":"见附件","Annotations":[{"Type":"file_citation","File_Id":"file-1","Filename":"report.docx"}]}]}]}`},
			{"messages Tool_Use input", `{"Messages":[{"Role":"assistant","Content":[{"Type":"tool_use","Name":"export.docx","Input":{"Filename":"out.docx","Source":{"Media_Type":"application/rtf"}}}]}]}`},
			{"messages tool_result text", officeMessagesBody(`{"Type":"tool_result","Content":[{"Type":"text","Text":"wrote out.docx (application/msword)"}]}`)},
			{"messages plain text document", officeMessagesBody(`{"Type":"document","Source":{"TYPE":"text","Media_Type":"text/plain","DATA":"data:application/msword;base64,AAAA 是 data URL 的写法"}}`)},
			{"pdf attachments", `{"Contents":[{"Parts":[{"InlineData":{"MimeType":"application/pdf","Data":"JVBERg==","DisplayName":"notes.docx.pdf"}}]}]}`},
		}},
		// 不分大小写的是键名。type 的值照旧要一字不差。
		{"type values", []officeDetectCase{
			{"responses upper type", officeResponsesBody(`{"type":"INPUT_FILE","name":"a.docx"}`)},
			{"messages capitalised type", officeMessagesBody(`{"type":"Document","name":"a.docx"}`)},
			{"chat capitalised type", officeChatBody(`{"Type":"File","Name":"a.docx"}`)},
		}},
		// 只有 ASCII 字母不分大小写。ſ（U+017F）按 Unicode 的折叠规则等于 s，全角字母、西里尔
		// 字母和没有点的 ı 只是长得像，都不算。
		{"look-alike letters", []officeDetectCase{
			{"contentſ", `{"contentſ":[{"parts":[` + doc + `]}]}`},
			{"partſ", `{"contents":[{"partſ":[` + doc + `]}]}`},
			{"meſsages", `{"meſsages":[{"content":[{"type":"file","file":{"filename":"a.docx"}}]}]}`},
			{"ſource", officeMessagesBody(`{"type":"image","ſource":{"media_type":"application/msword","data":"AAAA"}}`)},
			{"requeſt", `{"requeſt":{"contents":[{"parts":[` + doc + `]}]}}`},
			{"ſyſtemInſtruction", `{"ſyſtemInſtruction":{"parts":[` + doc + `]}}`},
			{"escaped long s", `{"content\u017f":[{"parts":[` + doc + `]}]}`},
			{"fullwidth", `{"ｃontents":[{"parts":[` + doc + `]}]}`},
			{"cyrillic", `{"сontents":[{"parts":[` + doc + `]}]}`},
			{"dotless i", officeGeminiBody(`{"ınlineData":{"mimeType":"application/msword","data":"AAAA"}}`)},
		}},
		// 键名一样、位置不对的，大小写怎么写都不算。
		{"misplaced", []officeDetectCase{
			{"InlineData on the request", `{"InlineData":{"MimeType":"application/msword","Data":"AAAA"},"Contents":[{"Parts":[{"Text":"hi"}]}]}`},
			{"MimeType in the generation config", `{"Contents":[{"Parts":[{"Text":"hi"}]}],"GenerationConfig":{"ResponseMimeType":"application/msword","MimeType":"application/msword"}}`},
			{"Filename in metadata", `{"Metadata":{"Filename":"a.docx","File":{"Filename":"a.docx"}},"Messages":[{"Role":"user","Content":"hi"}]}`},
		}},
	}
	return carries, plain
}

func TestRequestFeatureFoldKey(t *testing.T) {
	for key, want := range map[string]string{
		"":                         "",
		"contents":                 "contents",
		"inlineData":               "inlinedata",
		"INLINE_DATA":              "inline_data",
		"Generate_Content_Request": "generate_content_request",
		"MimeType9[]":              "mimetype9[]",
		"ſource":                   "ſource",
		"\u212aEY":                 "\u212aey",
		"ÀÉ":                       "ÀÉ",
		"İnlineData":               "İnlinedata",
		"\xff\xc3A":                "\xff\xc3a",
		strings.Repeat("A", requestFeatureMaxKnownKeyBytes): strings.Repeat("a", requestFeatureMaxKnownKeyBytes),
		// 比认识的键都长的不用看。
		strings.Repeat("A", requestFeatureMaxKnownKeyBytes+1): strings.Repeat("A", requestFeatureMaxKnownKeyBytes+1),
	} {
		input := []byte(key)
		var buffer [requestFeatureMaxKnownKeyBytes]byte
		require.Equal(t, want, string(requestFeatureFoldKey(buffer[:0], input)), "%q", key)
		require.Equal(t, key, string(input), "the key itself is left alone")
	}
	for _, known := range officeGenKeys {
		require.LessOrEqual(t, len(known), requestFeatureMaxKnownKeyBytes, known)
	}
}

// 其他测试里写明了结论的请求体，把所有键名换一种大小写，结论不变。键名是连同被跳过的部分
// 一起换的：工具声明、工具参数里的键换了大小写，也还是不算。
func TestDetectRequestFeatures_OfficeKeyCaseKeepsVerdict(t *testing.T) {
	carries, plain := officeExpectedBodies()
	payloadCarries, payloadPlain := officePayloadBodies()
	for index := 0; index < len(payloadCarries); index += 5 {
		carries = append(carries, payloadCarries[index])
	}
	for index := 0; index < len(payloadPlain); index += 5 {
		plain = append(plain, payloadPlain[index])
	}
	fieldCarries, fieldPlain := officeFieldBodies()
	carries, plain = append(carries, fieldCarries...), append(plain, fieldPlain...)

	rng := rand.New(rand.NewSource(20261229))
	asciiUpper := func(key string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' {
				return r - ('a' - 'A')
			}
			return r
		}, key)
	}
	recasings := map[string]func(string) string{
		"upper": asciiUpper,
		"lower": officeRefLower,
		"capitalised": func(key string) string {
			if key == "" {
				return key
			}
			return asciiUpper(key[:1]) + key[1:]
		},
		"random": func(key string) string {
			return strings.Map(func(r rune) rune {
				switch {
				case r >= 'a' && r <= 'z' && rng.Intn(2) == 0:
					return r - ('a' - 'A')
				case r >= 'A' && r <= 'Z' && rng.Intn(2) == 0:
					return r + ('a' - 'A')
				}
				return r
			}, key)
		},
	}
	recased := 0
	for _, set := range []struct {
		want   bool
		bodies []string
	}{{true, carries}, {false, plain}} {
		for _, body := range set.bodies {
			tree, err := officeReferenceDecode([]byte(body))
			if err != nil {
				continue // 不成 JSON 的请求体没法改写
			}
			for _, name := range slices.Sorted(maps.Keys(recasings)) {
				rewritten := officeEncodePlainKeys(rng, officeRecaseKeys(tree, recasings[name]))
				got := DetectRequestFeatures(rewritten) != nil
				require.Equal(t, set.want, got, "%s keys\n%s\nwas\n%s", name, rewritten, body)
				recased++
			}
		}
	}
	t.Logf("%d rewritten bodies", recased)
	require.Greater(t, recased, 2000)
}

// officeRecaseKeys 把解出来的树里所有的键名交给 recase 改写，字符串换回普通的 string，
// 好交给 officeBodyWriter 写出来。
func officeRecaseKeys(value any, recase func(string) string) any {
	switch value := value.(type) {
	case officeRefObject:
		object := make(officeRefObject, 0, len(value))
		for _, member := range value {
			object = append(object, officeRefMember{key: recase(member.key), value: officeRecaseKeys(member.value, recase)})
		}
		return object
	case []any:
		elements := make([]any, 0, len(value))
		for _, element := range value {
			elements = append(elements, officeRecaseKeys(element, recase))
		}
		return elements
	case officeRefString:
		return value.value
	}
	return value
}

// officeEncodePlainKeys 和 officeEncodeBody 一样随机选写法，但键名照给的写，前面不加 BOM。
func officeEncodePlainKeys(rng *rand.Rand, value any) []byte {
	writer := officeBodyWriter{rng: rng, loose: rng.Intn(100) < 40}
	writer.value(value)
	return writer.out
}

// 请求体最前面的一个 UTF-8 BOM 跳过，其余照常。
func TestDetectRequestFeatures_LeadingBOM(t *testing.T) {
	const bom = "\uFEFF"
	carries, plain := officeAllExpectedBodies()
	for _, set := range []struct {
		want   bool
		bodies []string
	}{{true, carries}, {false, plain}} {
		for _, body := range set.bodies {
			for _, prefixed := range []string{bom + body, bom + "\r\n " + body} {
				got := DetectRequestFeatures([]byte(prefixed)) != nil
				require.Equal(t, set.want, got, prefixed)
			}
		}
	}

	office := officeGeminiBody(`{"inlineData":{"mimeType":"application/msword","data":"0M8R4A=="}}`)
	require.Equal(t, []string{RequestFeatureOfficeDocument}, DetectRequestFeatures([]byte(bom+office)))
	for name, body := range map[string]string{
		"bom alone":                    bom,
		"two boms":                     bom + bom + office,
		"bom after whitespace":         " " + bom + office,
		"bom before an array":          bom + "[" + office + "]",
		"half a bom":                   "\xEF\xBB" + office,
		"utf-16 bom":                   "\xFF\xFE" + office,
		"bom between members":          `{"model":"m",` + bom + office[1:],
		"bom inside the first key":     `{"` + bom + office[2:],
		"bom before a document's part": `{"contents":[{"parts":[` + bom + `{"inlineData":{"mimeType":"application/msword","data":"AAAA"}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Nil(t, DetectRequestFeatures([]byte(body)))
		})
	}
}
