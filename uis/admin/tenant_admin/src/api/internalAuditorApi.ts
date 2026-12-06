/**
 * Internal Auditor API — APISIX Route Registry
 *
 * ┌──────────────────────────────┬──────────────────────────────┬────────────────────────────────┬───────┐
 * │ UI Route                     │ APISIX Prefix                │ Backend Service                │ Port  │
 * ├──────────────────────────────┼──────────────────────────────┼────────────────────────────────┼───────┤
 * │ /audit-logs                  │ /audit                       │ audit-service                  │ 80    │
 * │ /internal-audit              │ /internal-auditor            │ internal-auditor-service       │ 80    │
 * └──────────────────────────────┴──────────────────────────────┴────────────────────────────────┴───────┘
 */

import apiClient from "@/services/api";

const BASE = "/internal-auditor";

// ─── Audit Plans ──────────────────────────────────────────────────────────────
export interface AuditPlan {
  id: string;
  planId: string;
  title: string;
  description: string;
  department: string;
  riskArea: string;
  plannedStart: string;
  plannedEnd: string;
  status: "draft" | "approved" | "in_progress" | "completed";
  auditorIds: string[];
  createdAt: string;
}

export const internalAuditorPlansApi = {
  list: (params?: { page?: number; limit?: number; status?: string; year?: number }) =>
    apiClient.get<{ items: AuditPlan[]; total: number }>(`${BASE}/api/v1/plans`, { params }).then((r) => r.data),

  getSummary: () =>
    apiClient.get<{ total: number; approved: number; inProgress: number; completed: number }>(`${BASE}/api/v1/plans/summary`).then((r) => r.data),
};

// ─── Audit Engagements ────────────────────────────────────────────────────────
export interface AuditEngagement {
  id: string;
  engagementId: string;
  planId: string;
  title: string;
  department: string;
  auditorIds: string[];
  status: "planned" | "fieldwork" | "reporting" | "closed";
  startDate: string;
  endDate?: string;
  findingsCount: number;
}

export const internalAuditorEngagementsApi = {
  list: (params?: { page?: number; limit?: number; status?: string }) =>
    apiClient.get<{ items: AuditEngagement[]; total: number }>(`${BASE}/api/v1/engagements`, { params }).then((r) => r.data),

  getActive: () =>
    apiClient.get<{ items: AuditEngagement[] }>(`${BASE}/api/v1/engagements/active`).then((r) => r.data),
};

// ─── Audit Findings ───────────────────────────────────────────────────────────
export interface AuditFinding {
  id: string;
  findingId: string;
  engagementId: string;
  title: string;
  severity: "low" | "medium" | "high" | "critical";
  status: "open" | "in_progress" | "resolved" | "closed";
  assignedTo: string;
  dueDate: string;
  createdAt: string;
}

export const internalAuditorFindingsApi = {
  list: (params?: { page?: number; limit?: number; severity?: string; status?: string }) =>
    apiClient.get<{ items: AuditFinding[]; total: number }>(`${BASE}/api/v1/findings`, { params }).then((r) => r.data),

  getSummary: () =>
    apiClient.get<{ total: number; open: number; overdue: number; closed: number }>(`${BASE}/api/v1/findings/summary`).then((r) => r.data),
};
