// Package main は ECS デプロイ完了通知 Lambda（Go 実装）。
//
// GitHub Actions から ECS デプロイ完了後に呼び出され、
// デプロイ結果（サービス名・タスク定義・ステータス）を
// SNS トピックへ通知する。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

// ── リトライ / ログ / メトリクス ──────────────────────────────

const (
	// RetryOperation はリトライのログ・計測に使う操作名。
	RetryOperation = "Publish"
	// DefaultMetricsNamespace は METRICS_NAMESPACE 未設定時に使う名前空間。
	DefaultMetricsNamespace = "AwsCicdEcsPipeline/DeployNotifier"
	// handlerDimension は全メトリクスに付与するディメンション値。
	// ディメンションは値の種類ごとに課金対象のメトリクスが増えるため、
	// 固定値ひとつに絞る。可変の値は SetProperty で持たせること。
	handlerDimension = "deploy-notifier"
)

// retrier は SNS Publish に使うリトライ実行器（retry.go を参照）。
// 値型なので、フックを差すときは呼び出しごとにコピーする。
// テストからは Sleep / Config を差し替えて実待機ゼロにできる。
var retrier = NewRetrier()

// newHandlerMetrics はテストから差し替えられるようにした生成関数。
var newHandlerMetrics = newMetrics

// newMetrics は環境変数を見てメトリクスを組み立てる。
//
// 名前空間が不正でも本処理は止めない。メトリクスは副次処理であり、
// デプロイ通知そのものを落とすほうが害が大きいため、既定値へ倒して継続する。
func newMetrics(logger *slog.Logger) *Metrics {
	dims := map[string]string{"Handler": handlerDimension}

	ns := strings.TrimSpace(os.Getenv("METRICS_NAMESPACE"))
	if ns == "" {
		ns = DefaultMetricsNamespace
	}
	if m, err := NewMetrics(MetricsOptions{Namespace: ns, Dimensions: dims}); err == nil {
		return m
	} else {
		logger.Warn("METRICS_NAMESPACE が不正です。既定の名前空間で初期化します",
			"namespace", ns, "error", err)
	}

	// DefaultMetricsNamespace と dims は定数なので、ここで失敗することはない。
	// その不変条件は TestNewMetrics_既定の名前空間なら必ず生成できる で固定している。
	m, _ := NewMetrics(MetricsOptions{Namespace: DefaultMetricsNamespace, Dimensions: dims})
	return m
}

// ── インターフェース ───────────────────────────────────────────

// SNSPublisher は SNS Publish 操作を抽象化するインターフェース。
type SNSPublisher interface {
	Publish(ctx context.Context, input *sns.PublishInput, opts ...func(*sns.Options)) (*sns.PublishOutput, error)
}

// ── イベント / レスポンス ─────────────────────────────────────

// DeployEvent は GitHub Actions から渡されるデプロイ情報。
type DeployEvent struct {
	Service        string `json:"service"`
	Cluster        string `json:"cluster"`
	TaskDefinition string `json:"task_definition"`
	ImageTag       string `json:"image_tag"`
	Status         string `json:"status"` // "success" | "failure"
	DeployedAt     string `json:"deployed_at,omitempty"`
}

// NotifyResult は Lambda のレスポンス。
type NotifyResult struct {
	MessageID string `json:"message_id"`
	Message   string `json:"message"`
}

// ── ハンドラー ────────────────────────────────────────────────

// Handler は DeployEvent を受け取り SNS へ通知する。
//
// logger が nil の場合は環境変数から既定のロガーを組み立てる
// （既存の呼び出し側を壊さないため、引数は増やさず内部で補う）。
func Handler(publisher SNSPublisher, topicArn string) func(ctx context.Context, event DeployEvent) (NotifyResult, error) {
	return HandlerWithLogger(publisher, topicArn, nil)
}

// HandlerWithLogger は Handler にロガーを明示できる版。
func HandlerWithLogger(publisher SNSPublisher, topicArn string, logger *slog.Logger) func(ctx context.Context, event DeployEvent) (NotifyResult, error) {
	if logger == nil {
		logger = NewLoggerFromEnv(LoggerOptions{})
	}
	return func(ctx context.Context, event DeployEvent) (NotifyResult, error) {
		// メトリクスは 1 回の起動で 1 ドキュメントにまとめるため、呼び出しごとに作る。
		metrics := newHandlerMetrics(logger)
		defer func() {
			// EMF は標準出力へ 1 行書くだけ。ここでの失敗で通知の成否は変えない。
			if err := metrics.Flush(); err != nil {
				logger.Warn("メトリクスの出力に失敗しました", "error", err)
			}
		}()

		if event.DeployedAt == "" {
			event.DeployedAt = time.Now().UTC().Format(time.RFC3339)
		}

		// サービス名・クラスター名・ステータスはディメンションにしない。
		// サービスとクラスターは値の種類が増え続けるし、ステータスも
		// 将来 "rollback" などが増えうる。増えた分だけ課金対象のメトリクスが
		// 作られるので、検索したいだけの値はプロパティへ寄せる。
		_ = metrics.SetProperty("service", event.Service)
		_ = metrics.SetProperty("cluster", event.Cluster)
		_ = metrics.SetProperty("deployStatus", event.Status)

		emoji := "✅"
		if event.Status != "success" {
			emoji = "❌"
			// デプロイ失敗そのものを数える。通知の成否とは別の軸なので
			// 別メトリクスにしておくと、デプロイ失敗率にアラームを張れる。
			_ = metrics.Count("DeployFailure", 1)
		}

		message := fmt.Sprintf(
			"%s ECS Deploy Notification\n\nCluster:  %s\nService:  %s\nTask Def: %s\nImage:    %s\nStatus:   %s\nTime:     %s",
			emoji,
			event.Cluster,
			event.Service,
			event.TaskDefinition,
			event.ImageTag,
			event.Status,
			event.DeployedAt,
		)

		subject := fmt.Sprintf("[ECS] Deploy %s - %s", event.Status, event.Service)

		// リトライ層へログとメトリクスのフックを差し込む
		// （Retrier は値型なのでコピーしてから設定する。パッケージ変数を
		//   書き換えると同時実行で干渉するため）。
		// OnRetry は 1 つしか持てないので、2 つのフックを合成して渡す。
		r := retrier
		logHook := RetryLogHook(logger, RetryOperation)
		metricsHook := RetryMetricsHook(metrics, RetryOperation)
		r.OnRetry = func(attempt int, delay time.Duration, err error) {
			logHook(attempt, delay, err)
			metricsHook(attempt, delay, err)
		}

		stopTimer := metrics.Timer("PublishLatency")
		out, err := RetryValue(ctx, r, RetryOperation, func(c context.Context) (*sns.PublishOutput, error) {
			return publisher.Publish(c, &sns.PublishInput{
				TopicArn: aws.String(topicArn),
				Subject:  aws.String(subject),
				Message:  aws.String(message),
			})
		})
		// 失敗時も所要時間を残す。遅くて落ちたのか即落ちたのかで原因が変わる。
		_ = stopTimer()
		if err != nil {
			logger.Error("SNS への通知に失敗しました",
				"operation", RetryOperation,
				"service", event.Service,
				"status", event.Status,
				"error", err,
			)
			_ = metrics.Count("NotificationError", 1)
			return NotifyResult{}, fmt.Errorf("sns publish failed: %w", err)
		}

		logger.Info("デプロイ通知を送信しました",
			"operation", RetryOperation,
			"service", event.Service,
			"cluster", event.Cluster,
			"status", event.Status,
			"messageId", aws.ToString(out.MessageId),
		)
		_ = metrics.Count("NotificationSuccess", 1)

		return NotifyResult{
			MessageID: aws.ToString(out.MessageId),
			Message:   message,
		}, nil
	}
}

// ── エントリーポイント ────────────────────────────────────────

func main() {
	topicArn := os.Getenv("SNS_TOPIC_ARN")
	if topicArn == "" {
		panic("SNS_TOPIC_ARN is required")
	}

	cfg := aws.Config{Region: os.Getenv("AWS_REGION")}
	if cfg.Region == "" {
		cfg.Region = "ap-northeast-1"
	}

	client := sns.NewFromConfig(cfg)
	lambda.Start(Handler(client, topicArn))
}
