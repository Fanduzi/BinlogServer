import { mockScenarios } from '../../../../frontend/src/mocks/mock-data.js'

export type MockScenario =
  | 'empty'
  | 'healthy'
  | 'pagination'
  | 'starting'
  | 'anomaly'
  | 'upload-failed'
  | 'auth-required'
  | 'cluster-degraded'
  | 'lease-risk'
  | 'control-plane-down-worker-running'
  | 'single-process'
  | 'disk-leftover'
  | 'resume-identity'
  | 'source-switch'

export interface MockTaskRow {
  task: any
  replication: any
}

export const scenarios = mockScenarios as Record<MockScenario, any>
