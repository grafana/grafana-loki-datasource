import { groupBy, partition } from 'lodash';
import { Observable, type Subscriber, type Subscription, tap } from 'rxjs';
import { v4 as uuidv4 } from 'uuid';

import {
  arrayToDataFrame,
  type DataQueryRequest,
  type DataQueryResponse,
  DataTopic,
  dateTime,
  LoadingState,
  rangeUtil,
  store,
  type TimeRange,
} from '@grafana/data';
import { config } from '@grafana/runtime';

import { LokiQueryType, LokiQueryDirection, SupportingQueryType } from './dataquery';
import { type LokiDatasource } from './datasource';
import {
  splitTimeRange as splitLogsTimeRange,
  splitTimeRangeAligned as splitLogsTimeRangeAligned,
} from './logsTimeSplitting';
import { combineResponses } from './mergeResponses';
import {
  splitTimeRange as splitMetricTimeRange,
  splitTimeRangeAligned as splitMetricTimeRangeAligned,
} from './metricTimeSplitting';
import { addQueryLimitsContext, isLogsQuery, isQueryWithRangeVariable } from './queryUtils';
import { isRetriableError } from './responseUtils';
import { trackGroupedQueries } from './tracking';
import { type LokiGroupedRequest, type LokiQuery } from './types';

export function partitionTimeRange(
  isLogsQuery: boolean,
  originalTimeRange: TimeRange,
  stepMs: number,
  duration: number
): TimeRange[] {
  const start = originalTimeRange.from.toDate().getTime();
  const end = originalTimeRange.to.toDate().getTime();

  let ranges: Array<[number, number]>;

  if ((config.featureToggles as Record<string, boolean | undefined>).lokiAlignedQuerySplitting) {
    ranges = isLogsQuery
      ? splitLogsTimeRangeAligned(originalTimeRange)
      : splitMetricTimeRangeAligned(originalTimeRange, stepMs);
  } else {
    ranges = isLogsQuery
      ? splitLogsTimeRange(start, end, duration)
      : splitMetricTimeRange(start, end, stepMs, duration);
  }

  return ranges.map(([start, end]) => {
    const from = dateTime(start);
    const to = dateTime(end);
    return {
      from,
      to,
      raw: { from, to },
    };
  });
}

// Histogram bounds describe coverage, rather than inclusive evaluation timestamps.
// Share aligned boundaries between chunks so only the original edges can require
// partial buckets, and no full bucket is lost between daily requests.
function partitionLogsVolumeTimeRange(range: TimeRange, stepMs: number, duration: number): TimeRange[] {
  stepMs = Math.trunc(stepMs);
  const chunks = partitionTimeRange(false, range, stepMs, duration);
  const boundaries = [range.from.valueOf()];
  for (const chunk of chunks.slice(1)) {
    const boundary = Math.trunc(chunk.from.valueOf() / stepMs) * stepMs;
    if (boundary > boundaries[boundaries.length - 1] && boundary < range.to.valueOf()) {
      boundaries.push(boundary);
    }
  }
  boundaries.push(range.to.valueOf());
  return boundaries.slice(1).map((end, i) => {
    const from = dateTime(boundaries[i]);
    const to = dateTime(end);
    return { from, to, raw: { from, to } };
  });
}

interface QuerySplittingOptions {
  /**
   * Tells the query splitting code to not emit partial updates. Only emit on error or when it finishes querying.
   */
  skipPartialUpdates?: boolean;
  /**
   * Do not retry failed queries.
   */
  disableRetry?: boolean;
  /**
   * The current index of all query attempts
   */
  shardQueryIndex?: number;
}

/**
 * Based in the state of the current response, if any, adjust target parameters such as `maxLines`.
 * For `maxLines`, we will update it as `maxLines - current amount of lines`.
 * At the end, we will filter the targets that don't need to be executed in the next request batch,
 * becasue, for example, the `maxLines` have been reached.
 */
export function adjustTargetsFromResponseState(targets: LokiQuery[], response: DataQueryResponse | null): LokiQuery[] {
  if (!response) {
    return targets;
  }

  return targets
    .map((target) => {
      if (!target.maxLines || !isLogsQuery(target.expr)) {
        return target;
      }
      const targetFrame = response.data.find((frame) => frame.refId === target.refId);
      if (!targetFrame) {
        return target;
      }
      const updatedMaxLines = target.maxLines - targetFrame.length;
      return {
        ...target,
        maxLines: updatedMaxLines < 0 ? 0 : updatedMaxLines,
      };
    })
    .filter((target) => target.maxLines === undefined || target.maxLines > 0);
}

const addLimitsToSplitRequests = (splitQueryIndex: number, shardQueryIndex: number, requests: LokiGroupedRequest[]) => {
  // requests has already been mutated
  return requests.map((r) => ({
    ...r,
    request: {
      ...r.request,
      targets: r.request.targets.map((t) => {
        // @todo if we retry the first request, we will strip out the query limits context
        if (splitQueryIndex === 0 && shardQueryIndex === 0) {
          // Don't pull from request if it has already been added by `addLimitsToShardGroups`
          return t.limitsContext === undefined ? addQueryLimitsContext(t, r.request) : t;
        }
        return { ...t, limitsContext: undefined };
      }),
    },
  }));
};

function runSplitGroupedQueries(
  datasource: LokiDatasource,
  requests: LokiGroupedRequest[],
  options: QuerySplittingOptions = {}
) {
  const responseKey = requests.length ? requests[0].request.queryGroupId : uuidv4();
  let mergedResponse: DataQueryResponse = { data: [], state: LoadingState.Streaming, key: responseKey };
  const totalRequests = Math.max(...requests.map(({ partition }) => partition.length));
  const longestPartition = requests.filter(({ partition }) => partition.length === totalRequests)[0].partition;

  let shouldStop = false;
  let subquerySubscription: Subscription | null = null;
  let retriesMap = new Map<string, number>();
  let retryTimer: ReturnType<typeof setTimeout> | null = null;
  let splitQueryIndex = 0;
  const shardQueryIndex = options.shardQueryIndex ?? 0;
  const estimatedBytes = new Map<string, string>();

  const runNextRequest = (subscriber: Subscriber<DataQueryResponse>, requestN: number, requestGroup: number) => {
    if (config.featureToggles.lokiQueryLimitsContext) {
      requests = addLimitsToSplitRequests(splitQueryIndex, shardQueryIndex, requests);
    }

    splitQueryIndex++;
    let retrying = false;

    if (subquerySubscription != null) {
      subquerySubscription.unsubscribe();
      subquerySubscription = null;
    }

    if (shouldStop) {
      subscriber.complete();
      return;
    }

    const done = () => {
      if (mergedResponse.state !== LoadingState.Error) {
        mergedResponse.state = LoadingState.Done;
      }

      subscriber.next(mergedResponse);
      subscriber.complete();
    };

    const nextRequest = () => {
      const { nextRequestN, nextRequestGroup } = getNextRequestPointers(requests, requestGroup, requestN);
      if (nextRequestN > 0 && nextRequestGroup >= 0) {
        runNextRequest(subscriber, nextRequestN, nextRequestGroup);
        return;
      }
      done();
    };

    const retry = (errorResponse?: DataQueryResponse) => {
      if (options.disableRetry) {
        return false;
      }
      try {
        if (errorResponse && !isRetriableError(errorResponse)) {
          return false;
        }
      } catch (e) {
        console.error(e);
        shouldStop = true;
        return false;
      }

      const key = `${requestN}-${requestGroup}`;
      const retries = retriesMap.get(key) ?? 0;
      if (retries > 0) {
        return false;
      }

      retriesMap.set(key, retries + 1);

      retryTimer = setTimeout(
        () => {
          runNextRequest(subscriber, requestN, requestGroup);
        },
        1500 * Math.pow(2, retries)
      ); // Exponential backoff

      retrying = true;

      return true;
    };

    const group = requests[requestGroup];
    const range = group.partition[requestN - 1];
    const targets = withNanosecondBounds(
      adjustTargetsFromResponseState(group.request.targets, mergedResponse),
      range,
      group.request.range
    ).map((target) => withQueryGroupEstimate(target, estimatedBytes));

    if (!targets.length) {
      nextRequest();
      return;
    }

    const subRequest = { ...requests[requestGroup].request, range, targets };
    // request may not have a request id
    if (group.request.requestId) {
      subRequest.requestId = `${group.request.requestId}_${requestN}`;
    }

    subquerySubscription = datasource.runQuery(subRequest).subscribe({
      next: (partialResponse) => {
        partialResponse = takeQueryGroupEstimates(partialResponse, estimatedBytes);
        if ((partialResponse.errors ?? []).length > 0 || partialResponse.error != null) {
          if (retry(partialResponse)) {
            return;
          }
          shouldStop = true;
        }
        mergedResponse = combineResponses(mergedResponse, partialResponse);
        if (!options.skipPartialUpdates) {
          mergedResponse = updateLoadingFrame(mergedResponse, subRequest, longestPartition, requestN);
        }

        if (mergedResponse.state === LoadingState.Error) {
          done();
        }
      },
      complete: () => {
        if (retrying) {
          return;
        }
        if (!options.skipPartialUpdates) {
          subscriber.next(mergedResponse);
        }
        nextRequest();
      },
      error: (error) => {
        subscriber.error(error);
        if (retry()) {
          return;
        }
      },
    });
  };

  const response = new Observable<DataQueryResponse>((subscriber) => {
    runNextRequest(subscriber, totalRequests, 0);
    return () => {
      shouldStop = true;
      if (retryTimer) {
        clearTimeout(retryTimer);
        retryTimer = null;
      }
      if (subquerySubscription != null) {
        subquerySubscription.unsubscribe();
        subquerySubscription = null;
      }
    };
  });

  return response;
}

export const LOADING_FRAME_NAME = 'loki-splitting-progress';
export const QUERY_GROUP_FRAME_NAME = 'loki-query-group';

// Loki returns its size estimate for a query group on the group's first split, in a frame without fields.
// The group's later splits send it back, so Loki gates them without estimating the group again.
function takeQueryGroupEstimates(response: DataQueryResponse, estimatedBytes: Map<string, string>): DataQueryResponse {
  const [carriers, data] = partition(response.data, (frame) => frame.name === QUERY_GROUP_FRAME_NAME);
  carriers.forEach((frame) => estimatedBytes.set(frame.refId, frame.meta?.custom?.estimatedBytes));
  return { ...response, data };
}

function withQueryGroupEstimate(target: LokiQuery, estimatedBytes: Map<string, string>): LokiQuery {
  const estimate = estimatedBytes.get(target.refId);
  return target.queryGroup && estimate
    ? { ...target, queryGroup: { ...target.queryGroup, estimatedBytes: estimate } }
    : target;
}

function updateLoadingFrame(
  response: DataQueryResponse,
  request: DataQueryRequest<LokiQuery>,
  partition: TimeRange[],
  requestN: number
): DataQueryResponse {
  if (isLogsQuery(request.targets[0].expr)) {
    return response;
  }
  response.data = response.data.filter((frame) => frame.name !== LOADING_FRAME_NAME);

  if (requestN <= 1) {
    return response;
  }

  const loadingFrame = arrayToDataFrame([
    {
      time: partition[0].from.valueOf(),
      timeEnd: partition[requestN - 2].to.valueOf(),
      isRegion: true,
      color: 'rgba(120, 120, 120, 0.1)',
    },
  ]);
  loadingFrame.name = LOADING_FRAME_NAME;
  loadingFrame.meta = {
    dataTopic: DataTopic.Annotations,
  };

  response.data.push(loadingFrame);

  return response;
}

function getNextRequestPointers(requests: LokiGroupedRequest[], requestGroup: number, requestN: number) {
  // There's a pending request from the next group:
  for (let i = requestGroup + 1; i < requests.length; i++) {
    const group = requests[i];
    if (group.partition[requestN - 1]) {
      return {
        nextRequestGroup: i,
        nextRequestN: requestN,
      };
    }
  }
  return {
    // Find the first group where `[requestN - 1]` is defined
    nextRequestGroup: requests.findIndex((group) => group?.partition[requestN - 1] !== undefined),
    nextRequestN: requestN - 1,
  };
}

function querySupportsSplitting(query: LokiQuery) {
  return (
    query.queryType !== LokiQueryType.Instant &&
    // Queries with $__range variable should not be split because then the interpolated $__range variable is incorrect
    // because it is interpolated on the backend with the split timeRange
    !isQueryWithRangeVariable(query.expr)
  );
}

// startNs and endNs refine the original range edges. Interior chunk edges are
// exact milliseconds, so only the chunk that still uses that edge keeps the bound.
function withNanosecondBounds(targets: LokiQuery[], chunk: TimeRange, original: TimeRange): LokiQuery[] {
  return targets.map((target) => {
    if (!target.startNs && !target.endNs) {
      return target;
    }
    return {
      ...target,
      startNs: chunk.from.valueOf() === original.from.valueOf() ? target.startNs : undefined,
      endNs: chunk.to.valueOf() === original.to.valueOf() ? target.endNs : undefined,
    };
  });
}

export function runSplitQuery(
  datasource: LokiDatasource,
  request: DataQueryRequest<LokiQuery>,
  options: QuerySplittingOptions = {}
) {
  const queries = request.targets
    .filter((query) => !query.hide)
    .filter((query) => query.expr)
    .map((query) => datasource.applyTemplateVariables(query, request.scopedVars, request.filters));
  const [nonSplittingQueries, normalQueries] = partition(queries, (query) => !querySupportsSplitting(query));
  const [logQueries, metricQueries] = partition(normalQueries, (query) => isLogsQuery(query.expr));

  request.queryGroupId = uuidv4();
  // Allow custom split durations for debugging, e.g. `localStorage.setItem('grafana.loki.querySplitInterval', 24 * 60 * 1000) // 1 hour`
  const debugSplitDuration = parseInt(store.get('grafana.loki.querySplitInterval'), 10);
  const oneDayMs = debugSplitDuration || 24 * 60 * 60 * 1000;
  const directionPartitionedLogQueries = groupBy(logQueries, (query) =>
    query.direction === LokiQueryDirection.Forward ? LokiQueryDirection.Forward : LokiQueryDirection.Backward
  );
  const requests: LokiGroupedRequest[] = [];

  for (const direction in directionPartitionedLogQueries) {
    const queries = directionPartitionedLogQueries[direction];
    const resolutionPartition = groupBy(queries, (query) => query.resolution || 1);
    for (const resolution in resolutionPartition) {
      const groupedRequest = {
        request: { ...request, targets: resolutionPartition[resolution] },
        partition: partitionTimeRange(true, request.range, request.intervalMs, oneDayMs),
      };

      if (direction === LokiQueryDirection.Forward) {
        groupedRequest.partition.reverse();
      }

      requests.push(groupedRequest);
    }
  }

  const stepMsPartition = groupBy(metricQueries, (query) =>
    calculateStep(request.intervalMs, request.range, query.resolution || 1, query.step)
  );
  const alignLogsVolumeBoundaries = (config.featureToggles as Record<string, boolean | undefined>)
    .lokiLogsVolumeBoundaryCoverage;

  for (const stepMs in stepMsPartition) {
    const targets = stepMsPartition[stepMs].map((q) => {
      const { maxLines, ...query } = q;
      return query;
    });
    const [volumeTargets, otherTargets] = partition(
      targets,
      (query) => alignLogsVolumeBoundaries && query.supportingQueryType === SupportingQueryType.LogsVolume
    );
    if (volumeTargets.length) {
      requests.push({
        request: {
          ...request,
          // Keep every chunk on the same grid, including when the full range
          // requires a larger safe step than an individual day would require.
          targets: volumeTargets.map((query) => ({ ...query, step: `${Math.trunc(Number(stepMs))}ms`, resolution: 1 })),
        },
        partition: partitionLogsVolumeTimeRange(request.range, Number(stepMs), oneDayMs),
      });
    }
    if (otherTargets.length) {
      requests.push({
        request: { ...request, targets: otherTargets },
        partition: partitionTimeRange(false, request.range, Number(stepMs), oneDayMs),
      });
    }
  }

  if (nonSplittingQueries.length) {
    requests.push({
      request: { ...request, targets: nonSplittingQueries },
      partition: [request.range],
    });
  }

  // Every split carries the range of its group, so Loki can gate and look up hints once for the whole group.
  for (const group of requests.filter(({ partition }) => partition.length > 1)) {
    const from = Math.min(...group.partition.map((range) => range.from.valueOf()));
    const to = Math.max(...group.partition.map((range) => range.to.valueOf()));
    group.request.targets = group.request.targets.map((target) => ({ ...target, queryGroup: { from, to } }));
  }

  const startTime = new Date();
  return runSplitGroupedQueries(datasource, requests, options).pipe(
    tap((response) => {
      if (response.state === LoadingState.Done) {
        trackGroupedQueries(response, requests, request, startTime);
      }
    })
  );
}

// Replicate from backend for split queries for now, until we can move query splitting to the backend
// https://github.com/grafana/grafana/blob/main/pkg/tsdb/loki/step.go#L23
function calculateStep(intervalMs: number, range: TimeRange, resolution: number, step: string | undefined) {
  // If we can parse step,the we use it
  // Otherwise we will calculate step based on interval
  const interval_regex = /(-?\d+(?:\.\d+)?)(ms|[Mwdhmsy])/;
  if (step?.match(interval_regex)) {
    return rangeUtil.intervalToMs(step) * resolution;
  }
  if (step?.match(/^\d+$/)) {
    return Number(step) * 1000 * resolution;
  }

  const newStep = intervalMs * resolution;
  const safeStep = (range.to.valueOf() - range.from.valueOf()) / 11000;
  return Math.ceil(Math.max(newStep, safeStep));
}
