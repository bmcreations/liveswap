# Rules

| Rule | Enforced by |
| --- | --- |
| A launch id and a pillSeq only move forward. Neither is a wall-clock reading. | `TestRelaunchOnTheSameTargetGetsANewID`, `TestPillSeqStaysAheadAfterRestart` |
| Name every platform liveswap serves, and the SDK it builds with, from the `platforms` table. | `TestErrorsNameEveryPlatform`, `TestPlatformCasesMatchTheTable`, `TestSDKFollowsThePlatformTable` |
