/**
 * Branch Manager API — APISIX Route Registry
 *
 * ┌──────────────────────────────┬──────────────────────────────┬────────────────────────────────┬───────┐
 * │ UI Route                     │ APISIX Prefix                │ Backend Service                │ Port  │
 * ├──────────────────────────────┼──────────────────────────────┼────────────────────────────────┼───────┤
 * │ /branches                    │ /branch-manager              │ branch-manager-service         │ 80    │
 * │ /branch-performance-map      │ /branch-manager              │ branch-manager-service         │ 80    │
 * └──────────────────────────────┴──────────────────────────────┴────────────────────────────────┴───────┘
 */

import apiClient from "@/services/api";
import { APISIX } from "./registry";

// ─── Staff Management ─────────────────────────────────────────────────────────
export interface StaffMember {
  id: string;
  staffId: string;
  fullName: string;
  email: string;
  phone: string;
  role: string;
  branchId: string;
  branchName: string;
  status: "active" | "inactive" | "on_leave";
  joinedAt: string;
}

export const branchManagerStaffApi = {
  list: (params?: { page?: number; limit?: number; branchId?: string; status?: string }) =>
    apiClient.get<{ items: StaffMember[]; total: number }>(`${APISIX.BRANCH_MANAGER}/api/v1/staff`, { params }).then((r) => r.data),

  getById: (id: string) =>
    apiClient.get<StaffMember>(`${APISIX.BRANCH_MANAGER}/api/v1/staff/${id}`).then((r) => r.data),
};

// ─── Schedule Management ──────────────────────────────────────────────────────
export interface Schedule {
  id: string;
  scheduleId: string;
  branchId: string;
  staffId: string;
  staffName: string;
  shift: string;
  date: string;
  status: "scheduled" | "completed" | "absent";
}

export const branchManagerScheduleApi = {
  list: (params?: { page?: number; limit?: number; branchId?: string; date?: string }) =>
    apiClient.get<{ items: Schedule[]; total: number }>(`${APISIX.BRANCH_MANAGER}/api/v1/schedules`, { params }).then((r) => r.data),

  getWeekly: (params?: { branchId?: string; week?: string }) =>
    apiClient.get<{ items: Schedule[] }>(`${APISIX.BRANCH_MANAGER}/api/v1/schedules/weekly`, { params }).then((r) => r.data),
};

// ─── Cash Management ──────────────────────────────────────────────────────────
export interface CashPosition {
  branchId: string;
  branchName: string;
  currency: string;
  openingBalance: number;
  receipts: number;
  payments: number;
  closingBalance: number;
  asOf: string;
}

export const branchManagerCashApi = {
  getPosition: (params?: { branchId?: string; date?: string }) =>
    apiClient.get<CashPosition>(`${APISIX.BRANCH_MANAGER}/api/v1/cash`, { params }).then((r) => r.data),

  getDaily: (params?: { branchId?: string; date?: string }) =>
    apiClient.get<CashPosition>(`${APISIX.BRANCH_MANAGER}/api/v1/cash/daily`, { params }).then((r) => r.data),
};

// ─── Dashboard ────────────────────────────────────────────────────────────────
export interface BranchDashboard {
  totalStaff: number;
  activeStaff: number;
  onLeave: number;
  incidentsToday: number;
  cashPosition: number;
  pendingApprovals: number;
  performanceScore: number;
}

export const branchManagerDashboardApi = {
  getDashboard: (params?: { branchId?: string }) =>
    apiClient.get<BranchDashboard>(`${APISIX.BRANCH_MANAGER}/api/v1/dashboard`, { params }).then((r) => r.data),

  getSummary: () =>
    apiClient.get<BranchDashboard>(`${APISIX.BRANCH_MANAGER}/api/v1/dashboard/summary`).then((r) => r.data),
};
