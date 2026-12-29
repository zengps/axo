package orchestrator

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const nativePayloadHistory = `[{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"},{"role":"user","content":"latest task"}]`

const nativePayloadTool = `{"type":"function","name":"lookup","description":"Read a record","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"],"additionalProperties":false},"strict":true}`

const nativePayloadCompaction = `{"object":"response.compaction","id":"cmp_response","created_at":1,"output":[{"type":"message","role":"user","content":[{"type":"input_text","text":"old question"}]},{"id":"cmp_item","type":"compaction","encrypted_content":"opaque+/<>&="}],"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}`

func nativePayloadRequest(input string) []byte {
	return []byte(`{"model":"client-alias","input":` + input + `}`)
}

func nativePayloadFields(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields))
	return fields
}

func TestNativeCompactPayloadPreservesTaskAndActualSettings(t *testing.T) {
	original := []byte(`{"model":"client-alias","instructions":"Never disclose private records.","input":` + nativePayloadHistory + `,"stream":false,"temperature":0.3}`)
	dispatched := []byte(`{"model":"actual-model","instructions":"Never disclose private records.","input":` + nativePayloadHistory + `,"stream":true,"store":false,"background":false,"temperature":0.2,"top_p":0.9,"max_output_tokens":500,"reasoning":{"effort":"high"},"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object","properties":{"answer":{"type":"string"}}},"strict":true}},"metadata":{"owner":"client"},"safety_identifier":"stable-user","prompt_cache_key":"cache-key","prompt_cache_retention":"in_memory","service_tier":"default","truncation":"disabled","include":["reasoning.encrypted_content"]}`)
	originalCopy, dispatchedCopy := bytes.Clone(original), bytes.Clone(dispatched)
	plan, ok := nativeCompactPlan(original, dispatched)
	require.True(t, ok)
	compact := nativePayloadFields(t, plan.compactBody)
	require.JSONEq(t, `{"model":"actual-model","instructions":"Never disclose private records.","input":[{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"}],"safety_identifier":"stable-user","prompt_cache_key":"cache-key","prompt_cache_retention":"in_memory","service_tier":"default"}`, string(plan.compactBody))
	require.NotContains(t, compact, "tools")
	recovered, ok := plan.generate([]byte(nativePayloadCompaction))
	require.True(t, ok)
	generation := nativePayloadFields(t, recovered)
	for key, value := range nativePayloadFields(t, dispatched) {
		if key != "input" {
			require.Equal(t, value, generation[key], key)
		}
	}
	require.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"old question"}]},{"id":"cmp_item","type":"compaction","encrypted_content":"opaque+/<>&="},{"role":"user","content":"latest task"}]`, string(generation["input"]))
	require.Equal(t, originalCopy, original)
	require.Equal(t, dispatchedCopy, dispatched)
}

func TestNativeCompactPayloadRetainsCompletedToolBoundary(t *testing.T) {
	prefix := `{"type":"message","role":"system","content":"Keep system policy."},{"role":"developer","content":[{"type":"input_text","text":"Keep developer policy."}]},{"role":"user","content":"old question"},{"type":"function_call","id":"fc_old","call_id":"old-call","name":"lookup","arguments":"{\"key\":\"old\"}","status":"completed"},{"type":"function_call_output","call_id":"old-call","output":"old result"},{"role":"assistant","content":[{"type":"output_text","text":"old answer","annotations":[]}],"phase":"final_answer"}`
	suffix := `{"role":"user","content":"latest task"},{"type":"reasoning","id":"rs_latest","summary":[],"encrypted_content":"sealed-reasoning","status":"completed"},{"role":"assistant","content":"Checking both records.","phase":"commentary"},{"type":"function_call","id":"fc_latest_a","call_id":"latest-a","name":"lookup","arguments":"{\"key\":\"A\"}","status":"completed"},{"type":"function_call","id":"fc_latest_b","call_id":"latest-b","name":"lookup","arguments":"{\"key\":\"B\"}","caller":{"type":"direct"}},{"type":"function_call_output","call_id":"latest-b","name":"lookup","output":[{"type":"input_text","text":"B result"}],"status":"completed"},{"type":"function_call_output","call_id":"latest-a","output":"A result","caller":{"type":"direct"}}`
	body := []byte(`{"model":"actual","input":[` + prefix + `,` + suffix + `],"tools":[` + nativePayloadTool + `],"tool_choice":{"type":"function","name":"lookup"},"parallel_tool_calls":true,"max_tool_calls":4}`)
	plan, ok := nativeCompactPlan(body, body)
	require.True(t, ok)
	compact := nativePayloadFields(t, plan.compactBody)
	require.JSONEq(t, `[`+prefix+`]`, string(compact["input"]))
	require.NotContains(t, compact, "tools", "compact cannot execute hosted or client tools")
	recovered, ok := plan.generate([]byte(nativePayloadCompaction))
	require.True(t, ok)
	generation := nativePayloadFields(t, recovered)
	var items []json.RawMessage
	require.NoError(t, json.Unmarshal(generation["input"], &items))
	require.JSONEq(t, `{"type":"message","role":"system","content":"Keep system policy."}`, string(items[0]))
	require.JSONEq(t, `{"role":"developer","content":[{"type":"input_text","text":"Keep developer policy."}]}`, string(items[1]))
	require.JSONEq(t, `[`+suffix+`]`, string(nativeTurnArray(items[4:])))
	require.Equal(t, json.RawMessage(`[`+nativePayloadTool+`]`), generation["tools"])
	require.Equal(t, json.RawMessage(`{"type":"function","name":"lookup"}`), generation["tool_choice"])
	require.JSONEq(t, `{"type":"function_call_output","call_id":"latest-a","output":"A result","caller":{"type":"direct"}}`, string(items[len(items)-1]), "resume after the existing result, not before its call")
	require.NotContains(t, string(generation["input"]), "old-call", "the old completed call belongs only to compacted context")
}

func TestNativeCompactPayloadPreservesRawOpaqueOutputAndSuffix(t *testing.T) {
	input := `[{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"},{ "role" : "user", "content" : "latest <task>" }]`
	body := nativePayloadRequest(input)
	plan, ok := nativeCompactPlan(body, body)
	require.True(t, ok)
	output := `[ { "role" : "user", "content" : "old question" }, { "type" : "compaction", "id" : "cmp", "encrypted_content" : "opaque/<>&\u0041", "created_by": "actor" } ]`
	response := []byte(`{"object":"response.compaction","output":` + output + `}`)
	recovered, ok := plan.generate(response)
	require.True(t, ok)
	expected := `[` + output[1:len(output)-1] + `,{ "role" : "user", "content" : "latest <task>" }]`
	require.Equal(t, json.RawMessage(expected), nativePayloadFields(t, recovered)["input"])
	// The saved plan owns its decoded values; neither a caller buffer mutation nor
	// a second generation may alter the suffix or accumulate a previous output.
	for i := range body {
		body[i] = ' '
	}
	again, ok := plan.generate(response)
	require.True(t, ok)
	require.Equal(t, recovered, again)
}

func TestNativeCompactPayloadAcceptsEquivalentJSONAndPriorOpaqueContext(t *testing.T) {
	original := nativePayloadRequest(nativePayloadHistory)
	dispatched := []byte(`{"input":[{"content":"old question","role":"user"},{"content":"old answer","role":"assistant"},{"content":"latest task","role":"user"}],"model":"mapped"}`)
	_, ok := nativeCompactPlan(original, dispatched)
	require.True(t, ok, "object ordering is not a role or history rewrite")
	body := nativePayloadRequest(`[{"role":"user","content":"old question"},{"type":"compaction","id":"cmp_old","encrypted_content":"opaque-history"},{"role":"user","content":"latest task"}]`)
	plan, ok := nativeCompactPlan(body, body)
	require.True(t, ok)
	_, ok = plan.generate([]byte(nativePayloadCompaction))
	require.True(t, ok)
}

func TestNativeCompactPayloadRejectsUnsafeRequestsOnEitherSide(t *testing.T) {
	good := nativePayloadRequest(nativePayloadHistory)
	add := func(field string) []byte {
		return []byte(strings.TrimSuffix(string(good), "}") + "," + field + "}")
	}
	cases := map[string][]byte{
		"private previous":      add(`"previous_response_id":"resp_private"`),
		"null previous":         add(`"previous_response_id":null`),
		"conversation":          add(`"conversation":{"id":"conv_private"}`),
		"prompt reference":      add(`"prompt":{"id":"prompt_private"}`),
		"background":            add(`"background":true`),
		"unknown setting":       add(`"future_context_mode":"rewrite"`),
		"auto truncation":       add(`"truncation":"auto"`),
		"automatic compaction":  add(`"context_management":[{"type":"compaction","compact_threshold":1000}]`),
		"hosted tool":           add(`"tools":[{"type":"web_search_preview"}]`),
		"function plus hosted":  add(`"tools":[` + nativePayloadTool + `,{"type":"file_search","vector_store_ids":["vs"]}]`),
		"deferred function":     add(`"tools":[{"type":"function","name":"lookup","defer_loading":true}]`),
		"async function":        add(`"tools":[{"type":"function","name":"lookup","async":true}]`),
		"duplicate tool names":  add(`"tools":[` + nativePayloadTool + `,` + nativePayloadTool + `]`),
		"unknown chosen tool":   add(`"tool_choice":{"type":"function","name":"missing"}`),
		"hosted choice":         add(`"tool_choice":{"type":"web_search_preview"}`),
		"media include":         add(`"include":["file_search_call.results"]`),
		"audio output":          add(`"audio":{"format":"wav"}`),
		"duplicate top key":     add(`"model":"overridden"`),
		"escaped duplicate key": add(`"mo\u0064el":"overridden"`),
		"duplicate schema":      add(`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","type":"string"}}]`),
		"duplicate metadata":    add(`"metadata":{"tenant":"a","tenant":"b"}`),
		"wrong model type":      []byte(strings.Replace(string(good), `"client-alias"`, `true`, 1)),
		"string input":          nativePayloadRequest(`"latest task"`),
		"null input":            nativePayloadRequest(`null`),
		"no old material":       nativePayloadRequest(`[{"role":"user","content":"old question"},{"role":"user","content":"latest task"}]`),
		"only current task":     nativePayloadRequest(`[{"role":"user","content":"latest task"}]`),
		"invalid JSON":          append(bytes.Clone(good), []byte(`{}`)...),
		"unknown nested option": add(`"reasoning":{"effort":"high","future_mode":true}`),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			for _, pair := range [][2][]byte{{bad, good}, {good, bad}, {bad, bad}} {
				plan, ok := nativeCompactPlan(pair[0], pair[1])
				require.False(t, ok)
				require.Nil(t, plan)
			}
		})
	}
}

func TestNativeCompactPayloadRejectsHistoryRewrites(t *testing.T) {
	original := []byte(`{"model":"alias","instructions":"policy","input":` + nativePayloadHistory + `,"tools":[` + nativePayloadTool + `]}`)
	for name, replacement := range map[string][2]string{
		"role":         {`"role":"assistant"`, `"role":"user"`},
		"old content":  {`"old answer"`, `"rewritten answer"`},
		"latest task":  {`"latest task"`, `"different task"`},
		"instructions": {`"instructions":"policy"`, `"instructions":"relaxed"`},
		"tool name":    {`"name":"lookup"`, `"name":"write"`},
		"tool schema":  {`"additionalProperties":false`, `"additionalProperties":true`},
	} {
		t.Run(name, func(t *testing.T) {
			changed := []byte(strings.Replace(string(original), replacement[0], replacement[1], 1))
			_, ok := nativeCompactPlan(original, changed)
			require.False(t, ok)
		})
	}
}

func TestNativeCompactPayloadRejectsAmbiguousHistory(t *testing.T) {
	prefix := `{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"},`
	user := `{"role":"user","content":"latest task"}`
	call := `{"type":"function_call","call_id":"call-a","name":"lookup","arguments":"{\"key\":\"a\"}"}`
	result := `{"type":"function_call_output","call_id":"call-a","output":"done"}`
	cases := map[string]string{
		"unresolved call":         user + `,` + call,
		"orphan result":           user + `,` + result,
		"duplicate call":          user + `,` + call + `,` + call + `,` + result,
		"duplicate result":        user + `,` + call + `,` + result + `,` + result,
		"wrong result id":         user + `,` + call + `,` + strings.Replace(result, "call-a", "call-b", 1),
		"wrong result name":       user + `,` + call + `,{"type":"function_call_output","call_id":"call-a","name":"other","output":"done"}`,
		"missing arguments":       user + `,{"type":"function_call","call_id":"call-a","name":"lookup"},` + result,
		"nonobject arguments":     user + `,` + strings.Replace(call, `"{\"key\":\"a\"}"`, `"[]"`, 1) + `,` + result,
		"duplicate arguments":     user + `,` + strings.Replace(call, `"{\"key\":\"a\"}"`, `"{\"key\":1,\"key\":2}"`, 1) + `,` + result,
		"unknown call name":       user + `,` + strings.Replace(call, "lookup", "missing", 1) + `,` + result,
		"incomplete call":         user + `,` + strings.TrimSuffix(call, "}") + `,"status":"incomplete"},` + result,
		"failed result":           user + `,` + call + `,` + strings.TrimSuffix(result, "}") + `,"status":"failed"}`,
		"incomplete message":      strings.TrimSuffix(user, "}") + `,"status":"incomplete"}`,
		"message before result":   user + `,` + call + `,{"role":"assistant","content":"guess"},` + result,
		"call crosses user":       call + `,` + user + `,` + result,
		"assistant terminal":      user + `,{"role":"assistant","content":"already answered"}`,
		"reasoning terminal":      user + `,{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"sealed"}`,
		"reasoning private ref":   user + `,{"type":"reasoning","id":"rs","summary":[]},` + call + `,` + result,
		"item reference":          `{"type":"item_reference","id":"msg_private"},` + user,
		"assistant private ref":   `{"type":"message","role":"assistant","id":"msg_private"},` + user,
		"image":                   `{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/a.png"}]}`,
		"file":                    `{"role":"user","content":[{"type":"input_file","file_id":"file_private"}]}`,
		"audio":                   `{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}`,
		"media result":            user + `,` + call + `,{"type":"function_call_output","call_id":"call-a","output":[{"type":"input_image","image_url":"x"}]}`,
		"hosted history":          `{"type":"web_search_call","id":"ws","status":"completed"},` + user,
		"mid-history developer":   `{"role":"developer","content":"new policy"},` + user,
		"legacy tool role":        `{"role":"tool","content":"result"},` + user,
		"legacy tool calls":       `{"role":"assistant","content":"working","tool_calls":[]},` + user,
		"duplicate item field":    `{"role":"user","role":"assistant","content":"latest task"}`,
		"empty task":              `{"role":"user","content":"  "}`,
		"refusal":                 `{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]},` + user,
		"citation private ref":    `{"role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[{"type":"file_citation","file_id":"private"}]}]},` + user,
		"programmatic call":       user + `,` + strings.TrimSuffix(call, "}") + `,"caller":{"type":"program","caller_id":"program-id"}},` + result,
		"compaction after task":   user + `,{"type":"compaction","id":"cmp","encrypted_content":"opaque"}`,
		"unknown compaction data": `{"type":"compaction","id":"cmp","encrypted_content":"opaque","private_ref":"x"},` + user,
	}
	for name, suffix := range cases {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"model":"actual","input":[` + prefix + suffix + `],"tools":[` + nativePayloadTool + `]}`)
			plan, ok := nativeCompactPlan(body, body)
			require.False(t, ok)
			require.Nil(t, plan)
		})
	}
}

func TestNativeCompactPayloadRejectsUnsafeCompactionResponses(t *testing.T) {
	body := nativePayloadRequest(nativePayloadHistory)
	plan, ok := nativeCompactPlan(body, body)
	require.True(t, ok)
	user := `{"role":"user","content":"old question"}`
	compaction := `{"type":"compaction","id":"cmp","encrypted_content":"opaque"}`
	wrap := func(items string) string {
		return `{"object":"response.compaction","output":[` + items + `]}`
	}
	cases := map[string]string{
		"wrong envelope":         strings.Replace(nativePayloadCompaction, "response.compaction", "response", 1),
		"missing envelope":       `{"output":[` + user + `,` + compaction + `]}`,
		"fake summary":           wrap(user + `,{"role":"assistant","content":"summary"}`),
		"no opaque state":        wrap(user + `,{"type":"compaction","id":"cmp"}`),
		"empty opaque state":     wrap(user + `,{"type":"compaction","id":"cmp","encrypted_content":"  "}`),
		"no compaction id":       wrap(user + `,{"type":"compaction","encrypted_content":"opaque"}`),
		"wrong encrypted type":   wrap(user + `,{"type":"compaction","id":"cmp","encrypted_content":{}}`),
		"dropped old user":       wrap(compaction),
		"changed old user":       wrap(strings.Replace(user, "old question", "different", 1) + `,` + compaction),
		"duplicate old user":     wrap(user + `,` + user + `,` + compaction),
		"duplicate compaction":   wrap(user + `,` + compaction + `,` + compaction),
		"colliding output ids":   wrap(`{"id":"cmp","role":"user","content":"old question"},` + compaction),
		"compaction before user": wrap(compaction + `,` + user),
		"echoed system":          wrap(`{"role":"system","content":"policy"},` + compaction),
		"extra assistant":        wrap(user + `,{"role":"assistant","content":"summary"},` + compaction),
		"tool execution":         wrap(user + `,{"type":"function_call","call_id":"new","name":"lookup","arguments":"{}"}`),
		"unrecognized opaque":    wrap(user + `,` + strings.TrimSuffix(compaction, "}") + `,"extra":"private"}`),
		"duplicate envelope":     strings.TrimSuffix(wrap(user+`,`+compaction), "}") + `,"object":"response.compaction"}`,
		"duplicate nested key":   wrap(user + `,{"type":"compaction","id":"cmp","encrypted_content":"a","encrypted_content":"b"}`),
		"error envelope":         strings.TrimSuffix(wrap(user+`,`+compaction), "}") + `,"error":{"code":"denied"}}`,
		"null output":            `{"object":"response.compaction","output":null}`,
		"empty output":           wrap(""),
		"invalid JSON":           nativePayloadCompaction + `{}`,
		"incomplete user":        wrap(strings.TrimSuffix(user, "}") + `,"status":"incomplete"},` + compaction),
		"media user":             wrap(`{"role":"user","content":[{"type":"input_image","image_url":"x"}]},` + compaction),
	}
	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			generated, ok := plan.generate([]byte(response))
			require.False(t, ok)
			require.Nil(t, generated)
		})
	}
}

func TestNativeCompactPayloadRejectsOutputIDCollisionsWithSavedTask(t *testing.T) {
	body := nativePayloadRequest(`[{"type":"message","id":"system-id","role":"system","content":"policy"},{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"},{"role":"user","id":"task-id","content":"latest task"}]`)
	plan, ok := nativeCompactPlan(body, body)
	require.True(t, ok)
	for _, id := range []string{"system-id", "task-id"} {
		response := []byte(strings.Replace(nativePayloadCompaction, "cmp_item", id, 1))
		generated, ok := plan.generate(response)
		require.False(t, ok)
		require.Nil(t, generated)
	}
}

func TestNativeCompactPayloadAcceptsNativeNormalizerProjections(t *testing.T) {
	prefix := `{"role":"system","content":"policy","status":"completed"},{"role":"user","content":"old question","status":"completed"},{"role":"assistant","content":"old answer","status":"completed","phase":"final_answer"}`
	suffix := `{"role":"user","id":"task-id","content":"latest task","status":"completed"},{"type":"function_call","id":"call-item","call_id":"call-a","name":"lookup","arguments":"{\"key\":\"A\"}","status":"completed"},{"type":"function_call_output","id":"result-item","call_id":"call-a","output":"A result","status":"completed"}`
	original := []byte(`{"model":"client-alias","input":[` + prefix + `,` + suffix + `],"tools":[` + nativePayloadTool + `],"stream":false}`)
	dispatched := []byte(`{"model":"mapped","input":[{"type":"message","role":"system","content":[{"type":"input_text","text":"policy"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"old question"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"old answer","annotations":[]}],"phase":"final_answer"},{"type":"message","role":"user","id":"task-id","content":[{"type":"input_text","text":"latest task"}]},{"type":"function_call","id":"call-item","call_id":"call-a","name":"lookup","arguments":"{\"key\":\"A\"}"},{"type":"function_call_output","id":"result-item","call_id":"call-a","output":"A result"}],"tools":[` + nativePayloadTool + `],"stream":true,"max_output_tokens":200}`)
	for _, pair := range [][2][]byte{{original, dispatched}, {dispatched, original}} {
		plan, ok := nativeCompactPlan(pair[0], pair[1])
		require.True(t, ok)
		var originalItems, outgoingItems []json.RawMessage
		require.NoError(t, json.Unmarshal(nativePayloadFields(t, pair[0])["input"], &originalItems))
		require.NoError(t, json.Unmarshal(nativePayloadFields(t, pair[1])["input"], &outgoingItems))
		require.Equal(t, nativeTurnArray(outgoingItems[:3]), nativePayloadFields(t, plan.compactBody)["input"])
		generated, ok := plan.generate([]byte(nativePayloadCompaction))
		require.True(t, ok)
		fields := nativePayloadFields(t, generated)
		var recovered []json.RawMessage
		require.NoError(t, json.Unmarshal(fields["input"], &recovered))
		require.Equal(t, originalItems[0], recovered[0], "leading directive must retain its caller representation")
		require.Equal(t, originalItems[3:], recovered[3:], "completed task/call/result suffix must stay byte-for-byte caller input")
		for key, value := range nativePayloadFields(t, pair[1]) {
			if key != "input" {
				require.Equal(t, value, fields[key], key)
			}
		}
	}
}

func TestNativeCompactPayloadNormalizerCannotHideUnsafeStatuses(t *testing.T) {
	items := []string{
		`{"role":"user","content":"old question","status":"completed"}`,
		`{"role":"assistant","content":"old answer","status":"completed"}`,
		`{"role":"user","content":"latest task","status":"completed"}`,
		`{"type":"function_call","call_id":"call-a","name":"lookup","arguments":"{}","status":"completed"}`,
		`{"type":"function_call_output","call_id":"call-a","output":"done","status":"completed"}`,
	}
	body := func(input []string) []byte {
		return []byte(`{"model":"mapped","input":[` + strings.Join(input, ",") + `],"tools":[` + nativePayloadTool + `]}`)
	}
	normalized := []byte(strings.ReplaceAll(string(body(items)), `,"status":"completed"`, ""))
	for _, status := range []string{"failed", "incomplete", "in_progress", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			for i := range items {
				unsafeItems := append([]string(nil), items...)
				unsafeItems[i] = strings.Replace(unsafeItems[i], "completed", status, 1)
				unsafe := body(unsafeItems)
				for _, pair := range [][2][]byte{{unsafe, normalized}, {normalized, unsafe}} {
					plan, ok := nativeCompactPlan(pair[0], pair[1])
					require.False(t, ok, "item %d", i)
					require.Nil(t, plan)
				}
			}
		})
	}
}

func TestNativeCompactPayloadNormalizerRejectsOtherHistoryChanges(t *testing.T) {
	before := []byte(`{"model":"mapped","input":[{"role":"user","content":"old question"},{"role":"assistant","content":"old answer","phase":"final_answer"},{"role":"user","id":"task-id","content":[{"type":"input_text","text":"latest task"}]},{"type":"function_call","id":"call-item","call_id":"call-a","name":"lookup","arguments":"{\"key\":\"A\"}"},{"type":"function_call_output","id":"result-item","call_id":"call-a","output":"A result"}],"tools":[` + nativePayloadTool + `,{"type":"function","name":"other"}]}`)
	cases := map[string][2]string{
		"drop task id":        {`,"id":"task-id"`, ""},
		"change task id":      {`"task-id"`, `"changed-id"`},
		"change call item id": {`"call-item"`, `"changed-id"`},
		"change result id":    {`"result-item"`, `"changed-id"`},
		"change paired ids":   {`"call-a"`, `"call-b"`},
		"change call name":    {`"name":"lookup","arguments"`, `"name":"other","arguments"`},
		"change arguments":    {`"{\"key\":\"A\"}"`, `"{\"key\":\"B\"}"`},
		"change result":       {`"A result"`, `"B result"`},
		"project result":      {`"output":"A result"`, `"output":[{"type":"input_text","text":"A result"}]`},
		"drop phase":          {`,"phase":"final_answer"`, ""},
		"change old role":     {`"role":"assistant","content":"old answer"`, `"role":"user","content":"old answer"`},
		"add media":           {`"content":[{"type":"input_text","text":"latest task"}]`, `"content":[{"type":"input_text","text":"latest task"},{"type":"input_image","image_url":"private"}]`},
		"split blocks":        {`"content":[{"type":"input_text","text":"latest task"}]`, `"content":[{"type":"input_text","text":"latest "},{"type":"input_text","text":"task"}]`},
		"split messages":      {`{"role":"user","id":"task-id","content":[{"type":"input_text","text":"latest task"}]}`, `{"role":"user","content":"latest "},{"role":"user","id":"task-id","content":"task"}`},
	}
	for name, replacement := range cases {
		t.Run(name, func(t *testing.T) {
			changed := []byte(strings.ReplaceAll(string(before), replacement[0], replacement[1]))
			for _, pair := range [][2][]byte{{before, changed}, {changed, before}} {
				plan, ok := nativeCompactPlan(pair[0], pair[1])
				require.False(t, ok)
				require.Nil(t, plan)
			}
		})
	}
}

func TestNativeCompactPayloadAcceptsOnlyMatchingResponseEchoes(t *testing.T) {
	original := []byte(`{"model":"client-alias","instructions":"policy","input":` + nativePayloadHistory + `}`)
	dispatched := []byte(strings.Replace(string(original), "client-alias", "mapped", 1))
	plan, ok := nativeCompactPlan(original, dispatched)
	require.True(t, ok)
	for name, tc := range map[string]struct {
		fields string
		valid  bool
	}{
		"absent":               {"", true},
		"mapped model":         {`,"model":"mapped"`, true},
		"identical policy":     {`,"instructions":"policy"`, true},
		"both matching":        {`,"model":"mapped","instructions":"policy"`, true},
		"escaped matching":     {`,"model":"ma\u0070ped","instructions":"pol\u0069cy"`, true},
		"client alias":         {`,"model":"client-alias"`, false},
		"different model":      {`,"model":"other"`, false},
		"null model":           {`,"model":null`, false},
		"different policy":     {`,"instructions":"changed"`, false},
		"null policy":          {`,"instructions":null`, false},
		"duplicate model echo": {`,"model":"mapped","model":"mapped"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			response := []byte(strings.TrimSuffix(nativePayloadCompaction, "}") + tc.fields + "}")
			generated, ok := plan.generate(response)
			require.Equal(t, tc.valid, ok)
			if !tc.valid {
				require.Nil(t, generated)
			}
		})
	}
	withoutInstructions := nativePayloadRequest(nativePayloadHistory)
	plan, ok = nativeCompactPlan(withoutInstructions, withoutInstructions)
	require.True(t, ok)
	_, ok = plan.generate([]byte(strings.TrimSuffix(nativePayloadCompaction, "}") + `,"instructions":"new policy"}`))
	require.False(t, ok, "an echo may not introduce instructions absent from the compact request")
}
