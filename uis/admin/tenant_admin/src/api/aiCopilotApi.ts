/**
 * AI Copilot API — APISIX Route Registry
 *
 * ┌──────────────────────────────┬─────────────────────────────┬──────────────────────────────┬───────┐
 * │ UI Route                     │ APISIX Prefix               │ Backend Service              │ Port  │
 * ├──────────────────────────────┼─────────────────────────────┼──────────────────────────────┼───────┤
 * │ /ai-copilot                  │ /ai-copilot                 │ ai-copilot-py                │ 9126  │
 * │ /ai-document-analysis        │ /ai-copilot                 │ ai-copilot-py                │ 9126  │
 * │ /ai-narrative                │ /ai-copilot                 │ ai-copilot-py                │ 9126  │
 * └──────────────────────────────┴─────────────────────────────┴──────────────────────────────┴───────┘
 */

import apiClient from "@/services/api";
import { APISIX } from "./registry";

// ─── Copilot Chat ─────────────────────────────────────────────────────────────
export interface ChatMessage {
  id: string;
  role: "system" | "user" | "assistant";
  content: string;
  model?: string;
  createdAt: string;
}

export interface ChatConversation {
  id: string;
  userId: string;
  title: string;
  status: string;
  createdAt: string;
  updatedAt: string;
}

export interface ChatRequest {
  message: string;
  conversationId?: string;
}

export interface ChatResponse {
  conversationId: string;
  reply: string;
  model: string;
  grounded: boolean;
  dataSources: string[];
}

export const aiCopilotApi = {
  listConversations: (params?: { page?: number; limit?: number }) =>
    apiClient.get<{ conversations: ChatConversation[]; count: number }>(
      `${APISIX.AI_COPILOT}/v1/copilot/conversations`,
      { params }
    ).then((r) => r.data),

  getMessages: (conversationId: string) =>
    apiClient.get<{ messages: ChatMessage[]; count: number }>(
      `${APISIX.AI_COPILOT}/v1/copilot/conversations/${conversationId}/messages`
    ).then((r) => r.data),

  sendMessage: (body: ChatRequest, idempotencyKey?: string) => {
    const headers: Record<string, string> = {};
    if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
    return apiClient.post<ChatResponse>(
      `${APISIX.AI_COPILOT}/v1/copilot/chat`,
      body,
      { headers }
    ).then((r) => r.data);
  },
};

// ─── Document Analysis ────────────────────────────────────────────────────────
export interface DocumentAnalysisRequest {
  documentType: "loan_application" | "kyc_document" | "insurance_claim" | "general";
  documentText: string;
  perspectives?: string[];
}

export interface DocumentAnalysisPerspective {
  perspective: string;
  assessment: Record<string, unknown>;
  model: string;
}

export interface DocumentAnalysisResponse {
  analysisId: string;
  documentType: string;
  perspectives: DocumentAnalysisPerspective[];
  structuredOutput: Record<string, unknown>;
  model: string;
}

export const aiDocumentAnalysisApi = {
  analyze: (body: DocumentAnalysisRequest, idempotencyKey?: string) => {
    const headers: Record<string, string> = {};
    if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
    return apiClient.post<DocumentAnalysisResponse>(
      `${APISIX.AI_DOCUMENT_ANALYSIS}/v1/ai/analyze-document`,
      body,
      { headers }
    ).then((r) => r.data);
  },
};

// ─── Narrative Generation ─────────────────────────────────────────────────────
export interface NarrativeRequest {
  reportType: "regulatory" | "board" | "risk" | "compliance" | "quarterly";
  periodStart?: string;
  periodEnd?: string;
  additionalContext?: string;
}

export interface NarrativeCitation {
  metric: string;
  value: number;
  source: string;
}

export interface NarrativeDataPoint {
  metric: string;
  value: number;
  source: string;
}

export interface NarrativeResponse {
  reportId: string;
  reportType: string;
  draftNarrative: string;
  citations: NarrativeCitation[];
  dataPoints: NarrativeDataPoint[];
  model: string;
}

export const aiNarrativeApi = {
  generate: (body: NarrativeRequest, idempotencyKey?: string) => {
    const headers: Record<string, string> = {};
    if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
    return apiClient.post<NarrativeResponse>(
      `${APISIX.AI_NARRATIVE}/v1/ai/narrative`,
      body,
      { headers }
    ).then((r) => r.data);
  },
};
