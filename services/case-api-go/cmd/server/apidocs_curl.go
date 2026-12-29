package main

// curl examples in the API reference (2026-12-29: "add example curl commands to each of the requests"): every
// operation carries one (x-codeSamples, shown by Redoc beside the request), built from its documented example body
// and query, with the ids as shell variables and the token from the key exchange in the introduction.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var camelBreak = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// shellVar: caseId -> $CASE_ID.
func shellVar(name string) string {
	return "$" + strings.ToUpper(camelBreak.ReplaceAllString(name, "${1}_${2}"))
}

// shellQuote: a value inside '…' for a POSIX shell.
func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

func curlSample(method, path string, op map[string]any, base string) string {
	url := pathParam.ReplaceAllStringFunc(path, func(m string) string {
		name := strings.Trim(m, "{}")
		if name == "tenant" {
			return "fl"
		}
		return shellVar(name)
	})
	var query []string
	if ps, ok := op["parameters"].([]map[string]any); ok {
		for _, p := range ps {
			if p["in"] == "query" && p["required"] == true {
				query = append(query, fmt.Sprintf("%s=%s", p["name"], strings.TrimPrefix(shellVar(fmt.Sprint(p["name"])), "$")))
			}
		}
	}
	if len(query) > 0 {
		url += "?" + strings.Join(query, "&")
	}
	lines := []string{"curl"}
	if method != "GET" {
		lines[0] += " -X " + method
	}
	lines[0] += ` "` + base + url + `"`
	lines = append(lines, `-H "Authorization: Bearer $TOKEN"`)
	if rb, ok := op["requestBody"].(map[string]any); ok {
		content, _ := rb["content"].(map[string]any)
		if mp, ok := content["multipart/form-data"].(map[string]any); ok {
			schema, _ := mp["schema"].(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			keys := make([]string, 0, len(props))
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				prop, _ := props[k].(map[string]any)
				if prop["format"] == "binary" {
					lines = append(lines, fmt.Sprintf(`-F "%s=@document.pdf"`, k))
				} else {
					lines = append(lines, fmt.Sprintf(`-F "%s=…"`, k))
				}
			}
		} else if js, ok := content["application/json"].(map[string]any); ok {
			lines = append(lines, `-H "Content-Type: application/json"`)
			ex := js["example"]
			if ex == nil {
				ex = map[string]any{}
			}
			b, _ := json.MarshalIndent(ex, "", "  ")
			lines = append(lines, "-d "+shellQuote(string(b)))
		}
	}
	return strings.Join(lines, " \\\n  ")
}
