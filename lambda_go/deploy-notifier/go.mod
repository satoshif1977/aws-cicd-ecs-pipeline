module github.com/satoshif1977/aws-cicd-ecs-pipeline/lambda_go/deploy-notifier

go 1.26

require (
	github.com/aws/aws-lambda-go v1.55.1
	github.com/aws/aws-sdk-go-v2 v1.49.0
	github.com/aws/aws-sdk-go-v2/service/sns v1.48.3
	github.com/aws/smithy-go v1.28.11
)

require (
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
)
