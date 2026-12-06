/**
 * Mortgage API — APISIX Route Registry
 *
 * ┌──────────────────────────────┬──────────────────────────────┬────────────────────────────────┬───────┐
 * │ UI Route                     │ APISIX Prefix                │ Backend Service                │ Port  │
 * ├──────────────────────────────┼──────────────────────────────┼────────────────────────────────┼───────┤
 * │ /mortgage-banking            │ /mortgage                    │ mortgage-service               │ 80    │
 * │ /mortgage-portal             │ /mortgage                    │ mortgage-service               │ 80    │
 * └──────────────────────────────┴──────────────────────────────┴────────────────────────────────┴───────┘
 */

import apiClient from "@/services/api";
import { APISIX } from "./registry";

// ─── Mortgage Applications ────────────────────────────────────────────────────
export interface MortgageApplication {
  id: string;
  applicationId: string;
  applicantName: string;
  applicantEmail: string;
  applicantPhone: string;
  propertyValue: number;
  loanAmount: number;
  interestRate: number;
  tenor: number;
  status: "draft" | "submitted" | "pre_qualified" | "under_review" | "credit_committee" | "approved" | "declined" | "disbursed";
  productType: string;
  createdAt: string;
  updatedAt: string;
}

export const mortgageApplicationsApi = {
  list: (params?: { page?: number; limit?: number; status?: string; productType?: string }) =>
    apiClient.get<{ items: MortgageApplication[]; total: number }>(`${APISIX.MORTGAGE}/api/v1/mortgages/applications`, { params }).then((r) => r.data),

  getById: (id: string) =>
    apiClient.get<MortgageApplication>(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}`).then((r) => r.data),

  update: (id: string, body: Partial<MortgageApplication>) =>
    apiClient.put<MortgageApplication>(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}`, body).then((r) => r.data),

  approve: (id: string) =>
    apiClient.post(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}/approve`, {}).then((r) => r.data),

  decline: (id: string, reason?: string) =>
    apiClient.post(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}/decline`, { reason }).then((r) => r.data),

  submit: (id: string) =>
    apiClient.post(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}/submit`, {}).then((r) => r.data),

  underwrite: (id: string) =>
    apiClient.post(`${APISIX.MORTGAGE}/api/v1/mortgages/applications/${id}/underwrite`, {}).then((r) => r.data),
};

// ─── Active Mortgages ─────────────────────────────────────────────────────────
export interface ActiveMortgage {
  id: string;
  mortgageId: string;
  applicationId: string;
  borrowerName: string;
  propertyAddress: string;
  loanAmount: number;
  outstandingBalance: number;
  interestRate: number;
  monthlyPayment: number;
  nextPaymentDate: string;
  status: "active" | "arrears" | "defaulted" | "closed";
}

export const mortgagePortfolioApi = {
  getPortfolio: () =>
    apiClient.get<{ items: ActiveMortgage[]; total: number }>(`${APISIX.MORTGAGE}/api/v1/mortgages/portfolio`).then((r) => r.data),

  getById: (id: string) =>
    apiClient.get<ActiveMortgage>(`${APISIX.MORTGAGE}/api/v1/mortgages/${id}`).then((r) => r.data),

  getBalance: (id: string) =>
    apiClient.get<{ balance: number; currency: string }>(`${APISIX.MORTGAGE}/api/v1/mortgages/${id}/balance`).then((r) => r.data),

  getSchedule: (id: string) =>
    apiClient.get(`${APISIX.MORTGAGE}/api/v1/mortgages/${id}/schedule`).then((r) => r.data),
};
