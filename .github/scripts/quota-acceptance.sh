#!/usr/bin/env bash
# Run on disposable services only. Never stream raw test output to the job log.
set -euo pipefail
: "${QUOTA_TEST_POSTGRES:?}" "${PERSONAL_TEST_POSTGRES:?}" "${PERSONAL_TEST_REDIS:?}"
check() { node .github/scripts/check-quota-tests.mjs "$@"; }
suite() { go test -json -mod=readonly -p 1 -timeout 60m "$@"; }
pkg=github.com/codex2api
mkdir -p frontend/dist
touch frontend/dist/placeholder
for flag in '' '-race'; do
  echo "quota, providers and rollback $flag"
  suite $flag -count=1 -run '^Test(Quota(EndToEnd|CrashRecovery|Rollout|Reference|PolicyPostgresConvergence|ShadowBatch|ObserverBatch|SQLite(Statements|Commit)|QuoteSnapshot|SubscriptionFamil|QuoteEffectiveSubscriptionModel|PlanRoutesNativeEligibility|GroupRouteWriteFence|Formal(GroupRoute|PermitEvidence|PostgresKeyLocks|DimensionInsertRollback|RecoveryIndexes))|ProviderAcceptance|Rollout)' \
    ./auth ./database ./proxy ./proxy/wsrelay ./cmd/quota_rollout |
    check "$pkg/proxy:TestQuotaEndToEnd" "$pkg/proxy/wsrelay:TestQuotaEndToEndRelay" \
      "$pkg/database:TestQuotaCrashRecovery/"{sqlite,postgres}/session-20 \
      "$pkg/database:TestQuotaRolloutRollback/"{sqlite,postgres} \
      "$pkg/proxy:TestProviderAcceptance"{Contract,Manual,Automatic,Continuation,WireIsolation} \
      "$pkg/auth:TestQuota"{ObserverBatch,PlanRoutesNativeEligibility} "$pkg/database:TestQuotaSQLite"{Statements,Commit} \
      "$pkg/proxy:TestQuota"{GroupRouteWriteFence,QuoteEffectiveSubscriptionModel} "$pkg/database:TestQuotaSubscriptionFamilyProjection" \
      "$pkg/database:TestQuota"{ShadowBatch,QuoteSnapshot,SubscriptionFamilies,FormalGroupRoute}/{sqlite,postgres} \
      "$pkg/database:TestQuotaFormal"{PermitEvidence,PostgresKeyLocks,DimensionInsertRollback,RecoveryIndexes} \
      "$pkg/auth:TestQuota"{RolloutEngines,RolloutOverload,ReferenceFortnight,PolicyPostgresConvergence} \
      "$pkg/cmd/quota_rollout:TestRollout"{Gate,Desktop,Evidence}
  echo "personal authorization $flag"
  suite $flag -count=3 -run '^TestPersonal(OAuth|Dashboard|Responses)' \
    ./cmd/personal_oauth ./auth ./database ./admin ./proxy |
    check "$pkg/cmd/personal_oauth:TestPersonalOAuthRestrictedSSH=3" "$pkg/admin:TestPersonalOAuthLegacyContract=3" \
      "$pkg/auth:TestPersonalOAuthSharedPostgresRedis=3" "$pkg/database:TestPersonalOAuthVault=3" \
      "$pkg/proxy:TestPersonalResponsesOffAndSelectionFences=3"
  echo "independent protocol fixtures $flag"
  go -C tools/protocolcheck test -json -mod=readonly -count=1 $flag ./... |
    check TestLocalContract TestCorpus TestStreamProjection TestProjectionRejectsHiddenProtocolChanges
  echo "PostgreSQL and Redis integration $flag"
  CODEX2API_TEST_POSTGRES_DSN="$QUOTA_TEST_POSTGRES" CODEX2API_TEST_REDIS_ADDR="$PERSONAL_TEST_REDIS" \
    suite $flag -count=1 -run '^(TestCodexHTTPRefreshCluster|TestAPIKeyAuthCacheRedisAcrossInstances)$' ./proxy |
    check "$pkg/proxy:TestCodexHTTPRefreshCluster" "$pkg/proxy:TestAPIKeyAuthCacheRedisAcrossInstances"
  echo "three instances and 10000 logical requests $flag"
  QUOTA_TEST_CLUSTER=1 CODEX2API_TEST_REDIS_ADDR="$PERSONAL_TEST_REDIS" \
    suite $flag -count=1 -run '^TestQuotaRecoveryCluster$' ./database | check "$pkg/database:TestQuotaRecoveryCluster"
done
echo 'repeat recovery and replay under fault injection'
suite -count=20 -run '^Test(Quota(EndToEnd|PlanStopAndRestart|PlanFallbackRechecksAdmission|ShadowQueueClose|FormalSharedAndFaults|FormalRecoveryFault)|APIKeyLimitsBatchMissCorruptionAndFailureUseSQL)$' ./auth ./database ./proxy |
  check "$pkg/auth:TestQuota"{PlanStopAndRestart,PlanFallbackRechecksAdmission,ShadowQueueClose}=20 \
    "$pkg/database:TestQuota"{FormalSharedAndFaults,FormalRecoveryFault}=20 \
    "$pkg/proxy:TestQuotaEndToEnd/D08_refresh=20" "$pkg/proxy:TestAPIKeyLimitsBatchMissCorruptionAndFailureUseSQL=20"
echo 'performance harness smoke only'
for driver in sqlite postgres; do
  echo "performance harness $driver"
  QUOTA_PERFORMANCE_DRIVER="$driver" QUOTA_TEST_PERFORMANCE=smoke suite -count=1 -run '^TestQuotaPerformance$' ./proxy |
    check "$pkg/proxy:TestQuotaPerformance" "$pkg/proxy:TestQuotaPerformance/round_1/"{off,observe,enforce}
done
bench=$(go test -run '^$' -bench '^BenchmarkQuotaPreview$' -benchmem ./auth)
for n in 1 100; do
  grep -E "^BenchmarkQuotaPreview/subjects-$n(-[0-9]+)?[[:space:]]" <<<"$bench"
done
