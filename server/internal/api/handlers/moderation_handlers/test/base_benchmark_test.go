package moderation_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseModerationBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkClaimTicketHandler", Route: "POST /moderation/tickets/claim", Fn: BenchmarkClaimTicketHandler},
		{Name: "BenchmarkCloseTicketHandler", Route: "POST /moderation/tickets/close", Fn: BenchmarkCloseTicketHandler},
		{Name: "BenchmarkEscalateTicketHandler", Route: "POST /moderation/tickets/escalate", Fn: BenchmarkEscalateTicketHandler},
		{Name: "BenchmarkFinalVoteBlameHandler", Route: "POST /moderation/tickets/blame/final-vote", Fn: BenchmarkFinalVoteBlameHandler},
		{Name: "BenchmarkGetModerationQueueHandler", Route: "POST /moderation/queue", Fn: BenchmarkGetModerationQueueHandler},
		{Name: "BenchmarkModBatchLikeHandler", Route: "POST /moderation/batch-like", Fn: BenchmarkModBatchLikeHandler},
		{Name: "BenchmarkProposeBlameHandler", Route: "POST /moderation/tickets/blame/propose", Fn: BenchmarkProposeBlameHandler},
		{Name: "BenchmarkReleaseTicketHandler", Route: "POST /moderation/tickets/release", Fn: BenchmarkReleaseTicketHandler},
		{Name: "BenchmarkReplyTicketInfoHandler", Route: "POST /moderation/tickets/info/reply", Fn: BenchmarkReplyTicketInfoHandler},
		{Name: "BenchmarkRequestTicketInfoHandler", Route: "POST /moderation/tickets/info/request", Fn: BenchmarkRequestTicketInfoHandler},
		{Name: "BenchmarkReviewBlameHandler", Route: "POST /moderation/tickets/blame/review", Fn: BenchmarkReviewBlameHandler},
		{Name: "BenchmarkReviewQuarantineHandler", Route: "POST /moderation/quarantine/review", Fn: BenchmarkReviewQuarantineHandler},
		{Name: "BenchmarkTakedownContentHandler", Route: "POST /moderation/content/takedown", Fn: BenchmarkTakedownContentHandler},
	}
}
