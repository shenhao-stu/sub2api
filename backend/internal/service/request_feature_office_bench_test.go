//go:build unit

package service

import (
	"strconv"
	"strings"
	"testing"
)

// 20 MiB 上下的请求体，按字符串的多少和写法分几种。识别要对每个字符串的开头做内容嗅探，
// 这里量的是它在字符串很多的请求体上花多少时间：
//
//	go test -tags unit -run '^$' -bench '^BenchmarkDetectRequestFeatures_LargeBodies$' -benchtime 20x ./internal/service/
//
// 这个文件只用到 DetectRequestFeatures，可以原样拿到旧版本上跑，两边的数字直接比。

type requestFeatureBenchBody struct {
	name string
	body func(size int) string
}

func requestFeatureBenchBodies() []requestFeatureBenchBody {
	repeat := func(size int, unit func(n int) string) string {
		var out strings.Builder
		out.Grow(size + 4096)
		for n := 0; out.Len() < size; n++ {
			if n > 0 {
				out.WriteByte(',')
			}
			out.WriteString(unit(n))
		}
		return out.String()
	}
	// 开头的字母轮着换：e、d、U、0、D 开头的字符串过不了嗅探的第一道筛，要多看几个字节。
	openings := []string{"explain", "data", "Use", "0 results", "Describe", "the", "please", "what", "it", "in"}
	// Base64 写成的 PNG 以 iVBOR 开头。
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

	// 每个链接 4 KiB，查询串由同一个很短的参数重复而成。
	linksOf := func(size int, parameter string) string {
		link := "https://h/i.png?" + strings.Repeat(parameter, 4060/len(parameter))
		return `{"model":"gpt-5","messages":[{"role":"user","content":[` + repeat(size, func(int) string {
			return `{"type":"image_url","image_url":{"url":"` + link + `"}}`
		}) + `]}]}`
	}

	return []requestFeatureBenchBody{
		{"short text parts", func(size int) string {
			return `{"model":"gpt-5","messages":[` + repeat(size, func(n int) string {
				return `{"role":"user","content":[{"type":"text","text":"` + openings[n%len(openings)] + ` the quarterly numbers and compare them with last year"}]}`
			}) + `]}`
		}},
		{"short text parts with escapes", func(size int) string {
			return `{"model":"gpt-5","messages":[` + repeat(size, func(n int) string {
				return `{"role":"user","content":[{"type":"text","text":"` + openings[n%len(openings)] + ` the \"quarterly\" numbers\nand compare them with last year"}]}`
			}) + `]}`
		}},
		{"tool results of 4 KiB with escapes", func(size int) string {
			line := `    \"path\": \"src/app/main.go\",\n`
			return `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[` + repeat(size, func(n int) string {
				start := []string{`{\n`, `\n\n`, ` `, `error: `, `diff --git `, `Updated `, `0 files `, `exit 1\n`}[n%8]
				return `{"type":"tool_result","tool_use_id":"toolu_` + strconv.Itoa(n) + `","content":"` + start + strings.Repeat(line, 4096/len(line)) + `"}`
			}) + `]}]}`
		}},
		{"every string starts with an escape", func(size int) string {
			line := `\n    \"path\": \"src/app/main.go\",`
			return `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[` + repeat(size, func(n int) string {
				return `{"type":"text","text":"` + strings.Repeat(line, 4096/len(line)) + `"}`
			}) + `]}]}`
		}},
		{"small images as data urls", func(size int) string {
			return `{"model":"gpt-5","messages":[{"role":"user","content":[` + repeat(size, func(n int) string {
				return `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + png + `"}}`
			}) + `]}]}`
		}},
		{"small images as data urls with escaped slashes", func(size int) string {
			escaped := strings.ReplaceAll("data:image/png;base64,"+png, "/", `\/`)
			return `{"model":"gpt-5","messages":[{"role":"user","content":[` + repeat(size, func(n int) string {
				return `{"type":"image_url","image_url":{"url":"` + escaped + `"}}`
			}) + `]}]}`
		}},
		{"links of short plus parameters", func(size int) string {
			return linksOf(size, "+&")
		}},
		{"links of short percent parameters", func(size int) string {
			return linksOf(size, "%41&")
		}},
		// 名字里写着 over the limit 的用完了 requestFeatureMaxLinkParameters，认成有。
		{"links of short dotted parameters (over the limit)", func(size int) string {
			return linksOf(size, "%2Ea&")
		}},
		{"links of short slashed parameters (over the limit)", func(size int) string {
			return linksOf(size, "/.&")
		}},
		{"links of 65 byte parameters (over the limit)", func(size int) string {
			return linksOf(size, strings.Repeat("a", 63)+".+&")
		}},
		// 名字两头要去掉的空白和引号交替出现，每去掉一层都要重新看一遍的写法在这里最慢。
		{"links of parameters padded with spaces and quotes (over the limit)", func(size int) string {
			return linksOf(size, "a="+strings.Repeat("+'", 2020)+"a%3Bb.x&")
		}},
		{"links padded with spaces and quotes three levels deep (over the limit)", func(size int) string {
			return linksOf(size, "a=%2Fb%3Fa%3D%252Fb%253Fa%253D"+strings.Repeat("+'", 1990)+"a%25253Bb.x&")
		}},
		{"file names padded with spaces and quotes", func(size int) string {
			name := strings.Repeat(" '", 2020) + "a.x"
			return `{"model":"gpt-5","messages":[{"role":"user","content":[` + repeat(size, func(int) string {
				return `{"type":"file","file":{"filename":"` + name + `"}}`
			}) + `]}]}`
		}},
		{"skipped tool declarations", func(size int) string {
			return `{"tools":[{"functionDeclarations":[` + repeat(size, func(n int) string {
				return `{"name":"convert_` + strconv.Itoa(n) + `","description":"` + openings[n%len(openings)] + ` a file","parameters":{"type":"OBJECT","properties":{"mimeType":{"type":"STRING","enum":["application/pdf","text/plain"]},"encoding":{"type":"STRING","enum":["utf-8","de","en","US"]}}}}`
			}) + `]}],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		}},
		{"one large attachment", func(size int) string {
			return `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat(png[:len(png)-2], size/(len(png)-2)) + `"}},{"text":"看一下"}]}]}`
		}},
	}
}

func BenchmarkDetectRequestFeatures_LargeBodies(b *testing.B) {
	const size = 20 << 20
	for _, shape := range requestFeatureBenchBodies() {
		body := []byte(shape.body(size))
		b.Run(shape.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				if (DetectRequestFeatures(body) != nil) != strings.Contains(shape.name, "over the limit") {
					b.Fatal("wrong verdict")
				}
			}
		})
	}
}
