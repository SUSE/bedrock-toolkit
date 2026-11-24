package fleet

import "strings"

// EventsQueuePrefix starts the name of the SQS queue that fleet init --events makes for the report
// bucket's S3 notifications.
const EventsQueuePrefix = "bedrock-events-"

// EventsNotificationID is the ID of the bucket's notification to that queue.
const EventsNotificationID = "bedrock-admin-report-events"

// EventsQueueName is the name of the report bucket's event queue; EventsQueueName(bucket)+"-dlq" is
// its dead-letter queue. Both fit SQS's 80 characters and its alphabet (no dots).
func EventsQueueName(bucket string) string {
	name := EventsQueuePrefix + strings.ReplaceAll(bucket, ".", "-")
	if len(name) > 76 {
		name = strings.TrimRight(name[:76], "-")
	}
	return name
}
