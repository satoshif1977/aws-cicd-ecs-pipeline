package main

// main.go の Handler が metrics.go を「実際に経由している」ことを固定する。
//
// ユーティリティを置いただけで呼び出し元に結線していない、という欠陥は
// カバレッジでは検出できない（metrics_test.go だけなら 100% 近くになる）。
// ここでは Handler を実際に動かし、標準出力ではなくテスト用 Sink へ
// 流れてきた EMF ドキュメントを読んで、何が記録されたかを観測する。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

// ── ヘルパー ──────────────────────────────────────────────────

// metricsSink は newHandlerMetrics を差し替えて、EMF の出力先を奪う。
// Now も固定して、タイムスタンプと所要時間を決定的にする。
func metricsSink(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	original := newHandlerMetrics
	newHandlerMetrics = func(*slog.Logger) *Metrics {
		m, err := NewMetrics(MetricsOptions{
			Namespace:  DefaultMetricsNamespace,
			Sink:       buf,
			Dimensions: map[string]string{"Handler": handlerDimension},
			Now:        func() time.Time { return time.Unix(1700000000, 0).UTC() },
		})
		if err != nil {
			t.Fatalf("テスト用 Metrics の生成に失敗: %v", err)
		}
		return m
	}
	t.Cleanup(func() { newHandlerMetrics = original })
	return buf
}

// emfDoc は Sink に出た 1 行 JSON を読む。Flush されていなければ失敗する。
func emfDoc(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 {
		t.Fatal("EMF ドキュメントが出力されていない（Flush が結線されていない）")
	}
	if bytes.Count(raw, []byte("\n")) != 0 {
		t.Fatalf("EMF は 1 行であるべき: %s", raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("EMF が JSON ではない: %v (%s)", err, raw)
	}
	return doc
}

// metricNames は _aws.CloudWatchMetrics[0].Metrics[].Name を集める。
func metricNames(t *testing.T, doc map[string]any) map[string]bool {
	t.Helper()
	root, ok := doc["_aws"].(map[string]any)
	if !ok {
		t.Fatalf("_aws が無い: %v", doc)
	}
	cw, ok := root["CloudWatchMetrics"].([]any)
	if !ok || len(cw) == 0 {
		t.Fatalf("CloudWatchMetrics が無い: %v", root)
	}
	directive, ok := cw[0].(map[string]any)
	if !ok {
		t.Fatalf("MetricDirective が読めない: %v", cw[0])
	}
	defs, ok := directive["Metrics"].([]any)
	if !ok {
		t.Fatalf("Metrics が無い: %v", directive)
	}
	names := map[string]bool{}
	for _, d := range defs {
		if entry, ok := d.(map[string]any); ok {
			names[entry["Name"].(string)] = true
		}
	}
	return names
}

func metricsEvent(status string) DeployEvent {
	return DeployEvent{
		Service:        "my-service",
		Cluster:        "my-cluster",
		TaskDefinition: "my-task:1",
		ImageTag:       "sha-abc123",
		Status:         status,
	}
}

const metricsTopicArn = "arn:aws:sns:ap-northeast-1:123456789012:deploy-notify"

func okPublisher(id string) *mockSNS {
	return &mockSNS{
		publishFunc: func(context.Context, *sns.PublishInput, ...func(*sns.Options)) (*sns.PublishOutput, error) {
			return &sns.PublishOutput{MessageId: aws.String(id)}, nil
		},
	}
}

// ── テスト ────────────────────────────────────────────────────

func TestHandler_成功時にEMFドキュメントが出力される(t *testing.T) {
	buf := metricsSink(t)

	if _, err := Handler(okPublisher("msg-metrics"), metricsTopicArn)(
		context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("予期しないエラー: %v", err)
	}

	doc := emfDoc(t, buf)
	names := metricNames(t, doc)
	if !names["NotificationSuccess"] {
		t.Errorf("NotificationSuccess が記録されていない: %v", names)
	}
	if !names["PublishLatency"] {
		t.Errorf("PublishLatency が記録されていない: %v", names)
	}
	if names["NotificationError"] {
		t.Error("成功なのに NotificationError が記録されている")
	}
	if v, ok := doc["NotificationSuccess"].(float64); !ok || v != 1 {
		t.Errorf("NotificationSuccess = %v, want 1", doc["NotificationSuccess"])
	}
}

func TestHandler_ディメンションはHandlerだけにする(t *testing.T) {
	buf := metricsSink(t)

	if _, err := Handler(okPublisher("msg-dim"), metricsTopicArn)(
		context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("予期しないエラー: %v", err)
	}

	doc := emfDoc(t, buf)
	root := doc["_aws"].(map[string]any)
	cw := root["CloudWatchMetrics"].([]any)
	directive := cw[0].(map[string]any)
	dims, ok := directive["Dimensions"].([]any)
	if !ok || len(dims) != 1 {
		t.Fatalf("DimensionSet が 1 つではない: %v", directive["Dimensions"])
	}
	keys, ok := dims[0].([]any)
	if !ok || len(keys) != 1 || keys[0] != "Handler" {
		// サービス名などをディメンションにすると、値の種類だけ課金対象の
		// カスタムメトリクスが増える。ここで増殖を止める。
		t.Errorf("ディメンションは Handler だけであるべき: %v", dims[0])
	}
	if doc["Handler"] != handlerDimension {
		t.Errorf("Handler = %v, want %q", doc["Handler"], handlerDimension)
	}
}

func TestHandler_高カーディナリティの値はプロパティへ逃がす(t *testing.T) {
	buf := metricsSink(t)

	if _, err := Handler(okPublisher("msg-prop"), metricsTopicArn)(
		context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("予期しないエラー: %v", err)
	}

	doc := emfDoc(t, buf)
	for key, want := range map[string]string{
		"service":      "my-service",
		"cluster":      "my-cluster",
		"deployStatus": "success",
	} {
		if doc[key] != want {
			t.Errorf("プロパティ %s = %v, want %q", key, doc[key], want)
		}
	}
	// プロパティはメトリクス定義には出ない（＝課金対象にならない）
	names := metricNames(t, doc)
	for _, key := range []string{"service", "cluster", "deployStatus"} {
		if names[key] {
			t.Errorf("%s がメトリクスとして定義されている（プロパティであるべき）", key)
		}
	}
}

func TestHandler_デプロイ失敗はDeployFailureとして数える(t *testing.T) {
	buf := metricsSink(t)

	// 通知そのものは成功する。記録したいのは「デプロイが失敗した」という事実。
	if _, err := Handler(okPublisher("msg-failed-deploy"), metricsTopicArn)(
		context.Background(), metricsEvent("failure")); err != nil {
		t.Fatalf("通知は成功するはず: %v", err)
	}

	doc := emfDoc(t, buf)
	names := metricNames(t, doc)
	if !names["DeployFailure"] {
		t.Errorf("DeployFailure が記録されていない: %v", names)
	}
	if !names["NotificationSuccess"] {
		t.Error("通知は成功しているので NotificationSuccess も要る")
	}
	if doc["deployStatus"] != "failure" {
		t.Errorf("deployStatus = %v, want \"failure\"", doc["deployStatus"])
	}
}

func TestHandler_成功時はDeployFailureを数えない(t *testing.T) {
	buf := metricsSink(t)

	if _, err := Handler(okPublisher("msg-ok-deploy"), metricsTopicArn)(
		context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("予期しないエラー: %v", err)
	}
	if metricNames(t, emfDoc(t, buf))["DeployFailure"] {
		t.Error("デプロイ成功なのに DeployFailure が記録されている")
	}
}

func TestHandler_通知失敗時はNotificationErrorを数え所要時間も残す(t *testing.T) {
	wiringRetrier(t, 1)
	buf := metricsSink(t)

	mock := &mockSNS{
		publishFunc: func(context.Context, *sns.PublishInput, ...func(*sns.Options)) (*sns.PublishOutput, error) {
			return nil, retryTestAPIError("ValidationException", 0)
		},
	}
	if _, err := Handler(mock, metricsTopicArn)(context.Background(), metricsEvent("success")); err == nil {
		t.Fatal("エラーが返るはず")
	}

	names := metricNames(t, emfDoc(t, buf))
	if !names["NotificationError"] {
		t.Errorf("NotificationError が記録されていない: %v", names)
	}
	if !names["PublishLatency"] {
		// 「遅くて落ちた」のか「即落ちた」のかで原因が変わるため、
		// 失敗時も所要時間を残す必要がある。
		t.Errorf("失敗時にも PublishLatency を残すべき: %v", names)
	}
	if names["NotificationSuccess"] {
		t.Error("失敗なのに NotificationSuccess が記録されている")
	}
}

func TestHandler_リトライ時にRetryMetricsHookが発火する(t *testing.T) {
	wiringRetrier(t, 3)
	buf := metricsSink(t)

	calls := 0
	mock := &mockSNS{
		publishFunc: func(context.Context, *sns.PublishInput, ...func(*sns.Options)) (*sns.PublishOutput, error) {
			calls++
			if calls < 2 {
				return nil, retryTestThrottling
			}
			return &sns.PublishOutput{MessageId: aws.String("msg-retry-metrics")}, nil
		},
	}
	if _, err := Handler(mock, metricsTopicArn)(context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("リトライ後に成功するはず: %v", err)
	}

	doc := emfDoc(t, buf)
	names := metricNames(t, doc)
	for _, want := range []string{"RetryAttempt", "RetryDelay", "RetryAttemptNumber"} {
		if !names[want] {
			t.Errorf("%s が記録されていない: %v", want, names)
		}
	}
	if doc["retryOperation"] != RetryOperation {
		t.Errorf("retryOperation = %v, want %q", doc["retryOperation"], RetryOperation)
	}
}

func TestHandler_成功時はリトライのメトリクスを出さない(t *testing.T) {
	wiringRetrier(t, 3)
	buf := metricsSink(t)

	if _, err := Handler(okPublisher("msg-no-retry"), metricsTopicArn)(
		context.Background(), metricsEvent("success")); err != nil {
		t.Fatalf("予期しないエラー: %v", err)
	}
	if metricNames(t, emfDoc(t, buf))["RetryAttempt"] {
		t.Error("リトライしていないのに RetryAttempt が記録されている")
	}
}

// failingWriter は Flush を必ず失敗させる。
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("sink is broken") }

func TestHandler_メトリクスの出力に失敗しても通知は成功する(t *testing.T) {
	// メトリクスは副次処理。ここで本処理を落とすと、
	// 「通知は届いているのに Lambda が失敗扱い」になって害が大きい。
	original := newHandlerMetrics
	newHandlerMetrics = func(*slog.Logger) *Metrics {
		m, err := NewMetrics(MetricsOptions{
			Namespace: DefaultMetricsNamespace,
			Sink:      failingWriter{},
		})
		if err != nil {
			t.Fatalf("テスト用 Metrics の生成に失敗: %v", err)
		}
		return m
	}
	t.Cleanup(func() { newHandlerMetrics = original })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	result, err := HandlerWithLogger(okPublisher("msg-sink-broken"), metricsTopicArn, logger)(
		context.Background(), metricsEvent("success"))
	if err != nil {
		t.Fatalf("メトリクスの失敗で通知を落としてはいけない: %v", err)
	}
	if result.MessageID != "msg-sink-broken" {
		t.Errorf("MessageID = %q, want %q", result.MessageID, "msg-sink-broken")
	}
	// 黙って捨てるのではなく、警告は残す（気づけるようにする）
	if !bytes.Contains(logBuf.Bytes(), []byte("メトリクスの出力に失敗")) {
		t.Errorf("Flush 失敗の警告ログが無い: %s", logBuf.String())
	}
}

func TestNewMetrics_既定の名前空間なら必ず生成できる(t *testing.T) {
	// newMetrics は最後のフォールバックでエラーを捨てている。
	// その前提（定数の組み合わせは必ず成功する）をここで固定する。
	m, err := NewMetrics(MetricsOptions{
		Namespace:  DefaultMetricsNamespace,
		Dimensions: map[string]string{"Handler": handlerDimension},
	})
	if err != nil {
		t.Fatalf("既定値での生成は必ず成功するはず: %v", err)
	}
	if m == nil {
		t.Fatal("Metrics が nil")
	}
}

func TestNewMetrics_名前空間が不正でも既定値へ倒して継続する(t *testing.T) {
	t.Setenv("METRICS_NAMESPACE", "   ") // 空白のみ → 既定値へ

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	m := newMetrics(logger)
	if m == nil {
		t.Fatal("Metrics が nil（本処理を止めてはいけない）")
	}

	var out bytes.Buffer
	m.sink = &out
	if err := m.Count("Probe", 1); err != nil {
		t.Fatalf("記録に失敗: %v", err)
	}
	if err := m.Flush(); err != nil {
		t.Fatalf("Flush に失敗: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("EMF が JSON ではない: %v", err)
	}
	root := doc["_aws"].(map[string]any)
	directive := root["CloudWatchMetrics"].([]any)[0].(map[string]any)
	if directive["Namespace"] != DefaultMetricsNamespace {
		t.Errorf("Namespace = %v, want %q", directive["Namespace"], DefaultMetricsNamespace)
	}
}

func TestNewMetrics_環境変数の名前空間が使われる(t *testing.T) {
	t.Setenv("METRICS_NAMESPACE", "Custom/Namespace")

	m := newMetrics(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	var out bytes.Buffer
	m.sink = &out
	if err := m.Count("Probe", 1); err != nil {
		t.Fatalf("記録に失敗: %v", err)
	}
	if err := m.Flush(); err != nil {
		t.Fatalf("Flush に失敗: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("EMF が JSON ではない: %v", err)
	}
	root := doc["_aws"].(map[string]any)
	directive := root["CloudWatchMetrics"].([]any)[0].(map[string]any)
	if directive["Namespace"] != "Custom/Namespace" {
		t.Errorf("Namespace = %v, want %q", directive["Namespace"], "Custom/Namespace")
	}
}
