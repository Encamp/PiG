package ai

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pi-in-Go/PiG/telemetry"
)

// goroutineStart is one `go` statement or `x.Go(func() {...})` call in the package's production files.
type goroutineStart struct {
	file, function string
	body           *ast.BlockStmt
	problem        string
	pos            token.Position
}

// streamGoroutineExemptions lists the goroutine starts that serve no stream: authentication, OAuth callback servers, classifiers, model-store operations, and the race-mode pull shim (which catches and propagates panics to its caller, where waitBody recovers). The key is file and enclosing function; the value is how many starts that function holds.
var streamGoroutineExemptions = map[[2]string]int{
	{"auth_providers.go", "oauthRefresh"}:                                1,
	{"auth_resolve.go", "startOAuthRefreshWork"}:                         1,
	{"auth_reload.go", "AuthStorage.readLatestFile"}:                     1,
	{"auth_store.go", "InMemoryAuthStorage.withLockAsync"}:               1,
	{"classifier_join.go", "runJoined"}:                                  1,
	{"anthropic_federation.go", "anthropicTokenCache.startLocked"}:       1,
	{"in_memory_credential_store.go", "InMemoryCredentialStore.enqueue"}: 1,
	{"models_runtime.go", "Models.goOwned"}:                              1,
	{"models_runtime.go", "Models.goOperation"}:                          1,
	{"models_runtime_auth.go", "Models.LoginProvider"}:                   1,
	{"models_store_read.go", "FileModelsStore.readLatestFile"}:           1,
	{"oauth_callback_server.go", "StartOAuthCallbackServer"}:             1,
	{"oauth_callback_server.go", "WaitForCallbackOrManualInput"}:         1,
	{"oauth_callback_server.go", "manualCodeInteraction"}:                1,
	{"oauth_openai_chatgpt.go", "startChatGPTCallbackServer"}:            1,
	{"oauth_openai_chatgpt.go", "LoginOpenAIChatGPT"}:                    1,
	{"pull_race.go", "racePull.switchTo"}:                                1,
}

// TestStreamGoroutinesDeferRecoverFirst requires every goroutine the package starts to defer recoverStream as its first statement, so that a panic ends one stream instead of the process. A start that serves no stream is listed in streamGoroutineExemptions; a stale entry fails, and so does an entry whose function handles a stream.
func TestStreamGoroutinesDeferRecoverFirst(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	bedrock, err := filepath.Glob("providers/bedrock/*.go")
	if err != nil || len(bedrock) == 0 {
		t.Fatalf("scanning Bedrock: files=%d, error=%v", len(bedrock), err)
	}
	files = append(files, bedrock...)
	fset := token.NewFileSet()
	var parsed []*ast.File
	decls := map[string][]*ast.FuncDecl{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				decls[fn.Name.Name] = append(decls[fn.Name.Name], fn)
			}
		}
	}

	var starts []goroutineStart
	enclosing := map[[2]string]*ast.FuncDecl{}
	for _, file := range parsed {
		fileName := filepath.Base(fset.Position(file.Pos()).Filename)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			enclosing[[2]string{fileName, funcDeclName(fn)}] = fn
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				start := goroutineStart{file: fileName, function: funcDeclName(fn)}
				switch node := node.(type) {
				case *ast.GoStmt:
					start.pos = fset.Position(node.Pos())
					start.body, start.problem = goStatementBody(node.Call.Fun, decls)
				case *ast.CallExpr:
					selector, ok := node.Fun.(*ast.SelectorExpr)
					if !ok || selector.Sel.Name != "Go" || len(node.Args) != 1 {
						return true
					}
					start.pos = fset.Position(node.Pos())
					start.body, start.problem = goStatementBody(node.Args[0], decls)
				default:
					return true
				}
				starts = append(starts, start)
				return true
			})
		}
	}
	if len(starts) == 0 {
		t.Fatal("found no goroutine starts; the scan is broken")
	}

	unexempted := map[[2]string]int{}
	var failures []string
	for _, start := range starts {
		if start.problem == "" && defersRecoverFirst(start.body) {
			continue
		}
		key := [2]string{start.file, start.function}
		if _, exempt := streamGoroutineExemptions[key]; exempt {
			unexempted[key]++
			continue
		}
		problem := start.problem
		if problem == "" {
			problem = "first statement is not defer recoverStream(...)"
		}
		failures = append(failures, fmt.Sprintf("%s (%s): %s", start.pos, start.function, problem))
	}
	for key, want := range streamGoroutineExemptions {
		if got := unexempted[key]; got != want {
			failures = append(failures, fmt.Sprintf("exemption %s %s lists %d unrecovered starts, found %d", key[0], key[1], want, got))
		}
		if fn := enclosing[key]; fn != nil && handlesStream(fn) {
			failures = append(failures, fmt.Sprintf("exemption %s %s handles a stream", key[0], key[1]))
		}
	}
	slices.Sort(failures)
	for _, failure := range failures {
		t.Error(failure)
	}
}

func funcDeclName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	receiver := fn.Recv.List[0].Type
	if star, ok := receiver.(*ast.StarExpr); ok {
		receiver = star.X
	}
	if index, ok := receiver.(*ast.IndexExpr); ok {
		receiver = index.X
	}
	if ident, ok := receiver.(*ast.Ident); ok {
		return ident.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// goStatementBody resolves the function a go statement starts: a literal, or the one declaration of that name. An ambiguous name or a function value must be wrapped in a literal at the site.
func goStatementBody(fun ast.Expr, decls map[string][]*ast.FuncDecl) (*ast.BlockStmt, string) {
	var name string
	switch fun := fun.(type) {
	case *ast.FuncLit:
		return fun.Body, ""
	case *ast.Ident:
		name = fun.Name
	case *ast.SelectorExpr:
		name = fun.Sel.Name
	default:
		return nil, fmt.Sprintf("go statement starts %T; wrap it in a func literal", fun)
	}
	switch found := decls[name]; len(found) {
	case 0:
		return nil, fmt.Sprintf("go %s starts a function value; wrap it in a func literal", name)
	case 1:
		// Bedrock uses the provider kit's forwarding method. Verify the
		// delegation before following it to the guarded implementation.
		if name == "RunResponse" {
			body := found[0].Body
			if len(body.List) == 1 {
				if statement, ok := body.List[0].(*ast.ExprStmt); ok {
					if call, ok := statement.X.(*ast.CallExpr); ok {
						if target, ok := call.Fun.(*ast.SelectorExpr); ok && target.Sel.Name == "runResponse" {
							return goStatementBody(target, decls)
						}
					}
				}
			}
			return nil, "RunResponse must delegate directly to runResponse"
		}
		return found[0].Body, ""
	default:
		return nil, fmt.Sprintf("go %s names %d declarations; wrap it in a func literal", name, len(found))
	}
}

func defersRecoverFirst(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) == 0 {
		return false
	}
	deferred, ok := body.List[0].(*ast.DeferStmt)
	if !ok {
		return false
	}
	callee, ok := deferred.Call.Fun.(*ast.Ident)
	return ok && callee.Name == "recoverStream"
}

// handlesStream reports whether a function touches an assistant event stream or its builder.
func handlesStream(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok && (ident.Name == "AssistantMessageEventStream" || ident.Name == "assistantStreamBuilder") {
			found = true
		}
		return !found
	})
	return found
}

// streamPanicFamily is one provider family's minimal successful stream.
type streamPanicFamily struct {
	api      API
	provider string
	body     string
	make     func(baseURL string) Provider
}

func streamPanicFamilies() []streamPanicFamily {
	return []streamPanicFamily{
		{
			api: APIAnthropicMessages, provider: "anthropic",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			make: func(baseURL string) Provider {
				return NewAnthropicProvider(AnthropicConfig{APIKey: "test", Model: "claude-test", BaseURL: baseURL, ProviderID: "anthropic"})
			},
		},
		{
			api: APIOpenAIResponses, provider: "openai",
			body: "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg-1\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
				"data: {\"type\":\"response.content_part.added\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n" +
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg-1\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n",
			make: func(baseURL string) Provider {
				return NewOpenAIResponsesProvider(OpenAIResponsesConfig{APIKey: "test", Model: "gpt-test", BaseURL: baseURL, ProviderID: "openai"})
			},
		},
		{
			api: APIOpenAICompletions, provider: "openai",
			body: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			make: func(baseURL string) Provider {
				return NewOpenAIProvider(OpenAIConfig{APIKey: "test", Model: "gpt-test", BaseURL: baseURL, ProviderID: "openai"})
			},
		},
		{
			api: APIGoogleGenerativeAI, provider: "google",
			body: "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hel\"}]}}]}\n\n" +
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"lo\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}\n\n",
			make: func(baseURL string) Provider {
				return NewGoogleProvider(GoogleConfig{APIKey: "test", Model: "gemini-test", BaseURL: baseURL, ProviderID: "google"})
			},
		},
	}
}

func streamPanicTranscript() TranscriptContext {
	return NormalizeContext(Context{Messages: []Message{UserMessage{Content: UserText("hi"), Timestamp: 1}}})
}

// drainPanicStream iterates the stream and requests its result within a deadline, and returns the error events it saw.
func drainPanicStream(t *testing.T, stream *AssistantMessageEventStream) ([]ErrorEvent, *AssistantMessage) {
	t.Helper()
	type drained struct {
		errors []ErrorEvent
		result *AssistantMessage
	}
	done := make(chan drained, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go func() {
		var seen []ErrorEvent
		for event := range stream.Events(ctx) {
			if failure, ok := event.(ErrorEvent); ok {
				seen = append(seen, failure)
			}
		}
		done <- drained{errors: seen, result: stream.Result()}
	}()
	select {
	case out := <-done:
		return out.errors, out.result
	case <-ctx.Done():
		t.Fatal("stream did not end after the panic")
		return nil, nil
	}
}

// TestStreamDecoderPanicEndsStream panics inside each provider family's stream goroutine, at its second event, and requires the stream to end with one error event that names the provider and the panic.
func TestStreamDecoderPanicEndsStream(t *testing.T) {
	for _, family := range streamPanicFamilies() {
		t.Run(string(family.api), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, family.body)
			}))
			t.Cleanup(server.Close)
			var events atomic.Int32
			hook := func(context.Context, any, *Model) error {
				if events.Add(1) == 2 {
					panic("synthetic decoder fault")
				}
				return nil
			}
			stream, err := family.make(server.URL).Stream(t.Context(), streamPanicTranscript(), StreamOptions{OnProviderStreamEvent: hook})
			if err != nil {
				t.Fatal(err)
			}
			failures, result := drainPanicStream(t, stream)
			want := fmt.Sprintf("provider %s goroutine panicked: synthetic decoder fault", family.provider)
			if len(failures) != 1 {
				t.Fatalf("error events = %d, want 1 (result %#v)", len(failures), result)
			}
			failure := failures[0]
			if failure.Reason != StopReasonError || failure.Error.ErrorMessage != want {
				t.Fatalf("error event = %q %q, want %q %q", failure.Reason, failure.Error.ErrorMessage, StopReasonError, want)
			}
			if failure.Error.API != family.api || failure.Error.Provider != family.provider || failure.Error.Model == "" {
				t.Fatalf("error identity = %q/%q/%q, want %q/%q", failure.Error.API, failure.Error.Provider, failure.Error.Model, family.api, family.provider)
			}
			if result == nil || result.StopReason != StopReasonError || result.ErrorMessage != want {
				t.Fatalf("result = %#v, want the panic error", result)
			}
		})
	}
}

// panickingBody returns one valid SSE chunk, then panics on the next read.
type panickingBody struct {
	first []byte
	reads atomic.Int32
}

func (body *panickingBody) Read(buffer []byte) (int, error) {
	if body.reads.Add(1) == 1 {
		return copy(buffer, body.first), nil
	}
	panic("synthetic body fault")
}

func (body *panickingBody) Close() error { return nil }

// TestStreamBodyReaderPanicEndsStream panics inside the goroutine that reads a caller-supplied fetch client's response body, after one valid chunk, and requires the stream to end with the panic.
func TestStreamBodyReaderPanicEndsStream(t *testing.T) {
	for _, family := range streamPanicFamilies() {
		if family.api == APIGoogleGenerativeAI {
			continue // Google rejects a caller-supplied fetch client before it streams.
		}
		t.Run(string(family.api), func(t *testing.T) {
			first, _, _ := strings.Cut(family.body, "\n\n")
			fetch := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1, Request: request,
					Header: http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:   &panickingBody{first: []byte(first + "\n\n")},
				}, nil
			})}
			stream, err := family.make("https://example.invalid").Stream(t.Context(), streamPanicTranscript(), StreamOptions{Fetch: fetch})
			if err != nil {
				t.Fatal(err)
			}
			failures, result := drainPanicStream(t, stream)
			if len(failures) != 1 || !strings.Contains(failures[0].Error.ErrorMessage, "goroutine panicked: synthetic body fault") {
				t.Fatalf("error events = %#v, want one naming the panic", failures)
			}
			if result == nil || result.StopReason != StopReasonError || !strings.Contains(result.ErrorMessage, "goroutine panicked") {
				t.Fatalf("result = %#v, want the panic error", result)
			}
		})
	}
}

func TestStreamBuilderPanicRetainsPartial(t *testing.T) {
	builder := newAssistantStreamBuilder(t.Context(), APIOpenAICompletions, "custom-provider", "custom-model")
	go builder.runResponse(func() error {
		builder.textDelta("retained")
		panic("synthetic decoder fault")
	})
	failures, result := drainPanicStream(t, builder.stream)
	if len(failures) != 1 || result.StopReason != StopReasonError || result.ErrorMessage != "provider custom-provider goroutine panicked: synthetic decoder fault" {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
	if len(result.Content) != 1 || result.Content[0].(TextContent).Text != "retained" {
		t.Fatalf("partial = %#v", result.Content)
	}
}

func TestLazyStreamSetupPanicEndsStream(t *testing.T) {
	model := &Model{ID: "lazy-model", ProviderMeta: ProviderMetadata{API: APIOpenAIResponses, ProviderID: "custom-provider"}}
	stream := LazyStream(t.Context(), model, func(context.Context) (*AssistantMessageEventStream, error) {
		panic("setup fault")
	})
	failures, result := drainPanicStream(t, stream)
	if len(failures) != 1 || result.ErrorMessage != "provider custom-provider goroutine panicked: setup fault" || result.Model != model.ID {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
}

func TestPiMessagesStreamPanicEndsStream(t *testing.T) {
	provider := NewPiMessagesProvider(PiMessagesConfig{ProviderID: "custom-provider", Model: "gateway-model", GetAPIKey: func(context.Context) (string, error) {
		panic("credential callback fault")
	}})
	stream, err := provider.Stream(t.Context(), streamPanicTranscript(), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainPanicStream(t, stream)
	if len(failures) != 1 || result.ErrorMessage != "provider custom-provider goroutine panicked: credential callback fault" || result.API != APIPiMessages {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
}

func TestGoogleInteractionsStreamPanicEndsStream(t *testing.T) {
	provider := NewGoogleInteractionsProvider(GoogleInteractionsConfig{
		ProviderID: "google-interactions",
		Model:      "gemini-test",
		BaseURL:    "https://example.invalid",
	})
	bearer := "Bearer test"
	stream, err := provider.Stream(t.Context(), streamPanicTranscript(), StreamOptions{
		Headers: ProviderHeaders{"Authorization": &bearer},
		OnPayload: func(any, *Model) (any, error) {
			panic("interactions payload fault")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainPanicStream(t, stream)
	want := "provider google-interactions goroutine panicked: interactions payload fault"
	if len(failures) != 1 || result == nil || result.StopReason != StopReasonError || result.ErrorMessage != want || result.API != APIGoogleInteractions {
		t.Fatalf("terminal = %#v, errors = %#v; want %q", result, failures, want)
	}
}

func TestStreamPanicKeepsExistingTerminal(t *testing.T) {
	builder := newAssistantStreamBuilder(t.Context(), APIOpenAIResponses, "custom-provider", "custom-model")
	builder.done(StopReasonStop, nil, "")
	want := builder.stream.Result()
	builder.runResponse(func() error { panic("late panic") })
	_, got := drainPanicStream(t, builder.stream)
	if got != want || got.StopReason != StopReasonStop {
		t.Fatalf("terminal replaced: %#v", got)
	}
}

func TestBodyReadinessPanicCompletesSubsequentReadsAndJoins(t *testing.T) {
	for _, observed := range []bool{false, true} {
		t.Run(fmt.Sprint(observed), func(t *testing.T) {
			body := &panickingBody{first: []byte("first")}
			var readiness bodyReadiness = newOpaqueBodyReadiness(body)
			if observed {
				readiness = newObservedBodyReadiness(&observedResponseBody{ReadCloser: body, owner: &bodyReadOwner{}})
			}
			for index := range 3 {
				done := make(chan bodyReadSignal, 1)
				result, ready := readiness.begin(func(signal bodyReadSignal) { done <- signal })
				if !ready {
					select {
					case result = <-done:
					case <-t.Context().Done():
						t.Fatal("read never completed")
					}
				}
				if index == 0 {
					if string(result.data) != "first" || result.err != nil {
						t.Fatalf("first read = %#v", result)
					}
				} else if result.err == nil || result.err.Error() != "provider response-body goroutine panicked: synthetic body fault" {
					t.Fatalf("read %d = %#v", index, result)
				}
			}
			if err := readiness.Close(); err != nil {
				t.Fatal(err)
			}
			if got := body.reads.Load(); got != 2 {
				t.Fatalf("body read %d times after panic", got)
			}
		})
	}
}

// Exercise the production provider observer and the next successful call on the
// same provider. A panic must neither escape the producer nor poison its peers.
func TestProviderObserverPanicEndsOnlyItsStream(t *testing.T) {
	for _, family := range streamPanicFamilies() {
		t.Run(string(family.api), func(t *testing.T) {
			provider := family.make("https://example.invalid")
			fetch := sseResponse(family.body)
			if google, ok := provider.(*googleProvider); ok {
				google.client = providerHTTPClient(google.client, fetch)
				fetch = nil // Google owns its HTTP client and rejects the Fetch option.
			}
			var observed int
			stream, err := provider.Stream(t.Context(), streamPanicTranscript(), StreamOptions{Fetch: fetch, OnProviderStreamEvent: func(context.Context, any, *Model) error {
				observed++
				if observed == 2 {
					panic("observer fault")
				}
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			failures, result := drainPanicStream(t, stream)
			want := "provider " + family.provider + " goroutine panicked: observer fault"
			if len(failures) != 1 || result.StopReason != StopReasonError || result.ErrorMessage != want {
				t.Fatalf("terminal = %#v, errors = %#v; want %q", result, failures, want)
			}
			stream, err = provider.Stream(t.Context(), streamPanicTranscript(), StreamOptions{Fetch: fetch})
			if err != nil {
				t.Fatal(err)
			}
			if result := stream.Result(); result.StopReason != StopReasonStop {
				t.Fatalf("next call = %#v", result)
			}
		})
	}
}

func TestFauxStreamPanicEndsStream(t *testing.T) {
	provider := NewFauxProvider(FauxConfig{ProviderID: "custom-provider", Model: "faux-model"})
	provider.SetResponses([]FauxResponseStep{FauxStaticStep(FauxResponse{Content: []FauxContentBlock{FauxText("hello")}, StopReason: "stop"})})
	stream, err := provider.Stream(t.Context(), emptyTranscript(), StreamOptions{OnResponse: func(context.Context, ProviderResponse, *Model) error {
		panic("response callback fault")
	}})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainPanicStream(t, stream)
	if len(failures) != 1 || result.ErrorMessage != "provider custom-provider goroutine panicked: response callback fault" {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
}

func TestCodexBodyReaderPanicCompletesReadsAndJoins(t *testing.T) {
	body := &panickingBody{first: []byte("first")}
	closed := false
	reader := newCodexBodyReader(t.Context(), body, func() { closed = true }, nil, nil)
	for index := range 3 {
		completed := make(chan bodyReadSignal, 1)
		signal, ready := reader.readiness.begin(func(signal bodyReadSignal) { completed <- signal })
		if !ready {
			signal = <-completed
		}
		if index == 0 {
			if string(signal.data) != "first" || signal.err != nil {
				t.Fatalf("first read = %#v", signal)
			}
		} else if signal.err == nil || signal.err.Error() != "provider response-body goroutine panicked: synthetic body fault" {
			t.Fatalf("read %d = %#v", index, signal)
		}
	}
	reader.close()
	if !closed || body.reads.Load() != 2 {
		t.Fatalf("closed = %v, reads = %d", closed, body.reads.Load())
	}
}

type panickingCloseBody struct{ io.Reader }

func (panickingCloseBody) Close() error { panic("body close fault") }

func TestStreamClosePanicJoinsBodyReaders(t *testing.T) {
	for _, mode := range []string{"observed", "release", "opaque"} {
		t.Run(mode, func(t *testing.T) {
			for range 4 {
				body := panickingCloseBody{strings.NewReader("one")}
				var reader bodyReadiness
				if mode == "opaque" {
					reader = newOpaqueBodyReadiness(body)
				} else {
					r := newObservedBodyReadiness(&observedResponseBody{ReadCloser: body, owner: &bodyReadOwner{}})
					if mode == "release" {
						r.release = func() { _ = body.Close() }
					}
					reader = r
				}
				read := make(chan bodyReadSignal, 1)
				first, ready := reader.begin(func(signal bodyReadSignal) { read <- signal })
				if !ready {
					select {
					case first = <-read:
					case <-time.After(5 * time.Second):
						t.Fatal("no body read")
					}
				}
				if string(first.data) != "one" {
					t.Fatalf("first read = %#v", first)
				}
				builder := newAssistantStreamBuilder(t.Context(), APIAnthropicMessages, "anthropic", "test")
				go builder.runResponse(reader.Close)
				failures, result := drainPanicStream(t, builder.stream)
				if len(failures) != 1 || result.ErrorMessage != "provider anthropic goroutine panicked: body close fault" {
					t.Fatalf("terminal = %#v, errors = %#v", result, failures)
				}
				switch r := reader.(type) {
				case *observedBodyReadiness:
					select {
					case <-r.joined:
					default:
						t.Fatal("waitBody still running after close panic")
					}
					if r.buffer.buffer != nil {
						t.Fatal("read coroutine still holds its buffer")
					}
				case *opaqueBodyReadiness:
					if r.buffer.buffer != nil {
						t.Fatal("opaque reader still holds its buffer")
					}
				}
			}
		})
	}
	family := streamPanicFamilies()[0]
	provider := family.make("https://example.invalid")
	stream, err := provider.Stream(t.Context(), streamPanicTranscript(), StreamOptions{Fetch: sseResponse(family.body)})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainPanicStream(t, stream)
	if len(failures) != 0 || result.StopReason != StopReasonStop {
		t.Fatalf("next turn failed: %#v", result)
	}
}

func TestLazySetupPanicReleasesTelemetry(t *testing.T) {
	recorder := telemetry.NewInMemoryTelemetryContext()
	models := CreateModels(CreateModelsOptions{})
	model := aiTelemetryModel()
	result := aiTelemetryCaller(t, recorder, func(span telemetry.TelemetrySpan) *AssistantMessage {
		observer := observeModelRequest(model, &StreamOptions{Telemetry: span}, false, models.operations.Go)
		stream := models.lazyStream(t.Context(), model, func() (*AssistantMessageEventStream, error) { panic("setup fault") }, observer)
		_, result := drainPanicStream(t, stream)
		return result
	})
	closed := make(chan struct{})
	go func() { models.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Models.Close blocked after setup panic")
	}
	if result.StopReason != StopReasonError || len(recorder.GetSpans()) != 2 || recorder.GetSpans()[1].Status.Status != telemetry.SpanStatusCodeError {
		t.Fatalf("result=%#v, spans=%#v", result, recorder.GetSpans())
	}
}

func TestLazyObserverPanicKeepsWinningTerminal(t *testing.T) {
	winner := aiTelemetryMessage(StopReasonStop)
	var calls int
	var seen *AssistantMessage
	stream := startLazyStream(t.Context(), aiTelemetryModel(), func(context.Context) (*AssistantMessageEventStream, error) {
		inner := NewAssistantMessageEventStream()
		_ = inner.Push(DoneEvent{Reason: StopReasonStop, Message: winner})
		return inner, nil
	}, func(run func()) { run() }, &lazyObservation{observer: LazyStreamObserver{
		OnEvent:  func(AssistantMessageEvent) { panic("event fault") },
		OnResult: func(result *AssistantMessage) { calls++; seen = result; panic("result fault") },
	}})
	failures, result := drainPanicStream(t, stream)
	if len(failures) != 0 || calls != 1 || seen != result || result.StopReason != StopReasonStop {
		t.Fatalf("calls=%d seen=%#v result=%#v errors=%#v", calls, seen, result, failures)
	}
}

type panicOnCancelBody struct{ reading, closed chan struct{} }

func (body *panicOnCancelBody) Read([]byte) (int, error) {
	close(body.reading)
	<-body.closed
	return 0, io.ErrClosedPipe
}
func (body *panicOnCancelBody) Close() error { close(body.closed); panic("cancel close fault") }

func TestStreamCancellationClosePanic(t *testing.T) {
	const endpoint = "https://example.invalid"
	mistral := MistralConfig{APIKey: "test", Model: "mistral-small-latest", ProviderID: "mistral", BaseURL: endpoint}
	providers := map[string]Provider{
		"responses": NewOpenAIResponsesProvider(OpenAIResponsesConfig{APIKey: "test", Model: "gpt-test", ProviderID: "openai", BaseURL: endpoint}),
		"codex":     NewOpenAICodexResponsesProvider(OpenAICodexResponsesConfig{APIKey: codexTestToken(t, "panic-account"), Model: "gpt-5.2", ProviderID: "openai-codex", BaseURL: endpoint}),
	}
	if !slices.Contains(strippedAPIs(), APIMistralConversations) {
		providers["mistral"] = newMistralTestProvider(mistral, nil)
	}
	for name, provider := range providers {
		for _, opaque := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/opaque=%t", name, opaque), func(t *testing.T) {
				body := &panicOnCancelBody{make(chan struct{}), make(chan struct{})}
				fetch := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1, Request: request, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}, nil
				})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opts := StreamOptions{Transport: TransportSSE, Fetch: fetch}
				if opaque {
					opts.Fetch = nil
					if name == "mistral" {
						provider = newMistralTestProvider(mistral, fetch)
					} else {
						provider.(*openAIResponsesProvider).client = fetch
					}
				}
				stream, err := provider.Stream(ctx, streamPanicTranscript(), opts)
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-body.reading:
				case <-time.After(3 * time.Second):
					t.Fatal("read did not start")
				}
				cancel()
				failures, result := drainPanicStream(t, stream)
				if len(failures) != 1 || result == nil || result.StopReason != StopReasonAborted && result.StopReason != StopReasonError {
					t.Fatalf("terminal=%#v, errors=%#v", result, failures)
				}
			})
		}
	}
}
