"""ai-copilot-py — Business logic layer for AI copilot operations.

Separates domain logic from HTTP handling. All functions are pure
(with respect to external state) and accept explicit dependencies.
"""

from __future__ import annotations
import json
import os
from typing import Any, Dict, List, Optional

OLLAMA_BASE_URL = os.getenv("OLLAMA_BASE_URL", "http://ollama:11434")
OLLAMA_MODEL = os.getenv("OLLAMA_MODEL", "qwen2.5:3b")


def build_chat_system_prompt(context_data: Dict[str, Any]) -> str:
    """Build a grounded system prompt from real platform data."""
    parts = [
        "You are a knowledgeable banking support assistant for 54Bank. "
        "Answer questions accurately based on the real platform data provided below. "
        "If you cannot answer from the data, say so clearly. "
        "Never invent account numbers, balances, or customer details. "
        "Cite the specific data points you used."
    ]
    accounts = context_data.get("accounts", [])
    if accounts:
        parts.append("Active Accounts:")
        for a in accounts:
            parts.append(
                f"- {a.get('account_number')} ({a.get('account_type')}): "
                f"{a.get('currency')} {a.get('balance')} — {a.get('customer_name')}"
            )
    products = context_data.get("products", [])
    if products:
        parts.append("Active Products:")
        for p in products:
            parts.append(
                f"- {p.get('product_code')} ({p.get('product_name')}): "
                f"{p.get('product_type')} @ {p.get('interest_rate')}%"
            )
    return "\n\n".join(parts)


def build_document_analysis_prompt(
    document_type: str,
    document_text: str,
    perspective: str,
) -> str:
    """Build a perspective-specific analysis prompt for a banking document."""
    perspective_instructions = {
        "credit_analyst": (
            "You are a senior credit analyst at 54Bank. Analyze the following banking document "
            "and provide a structured assessment covering: credit risk, repayment capacity, "
            "collateral adequacy, and recommendation. Return ONLY valid JSON."
        ),
        "compliance_officer": (
            "You are a compliance officer at 54Bank. Analyze the following banking document "
            "for regulatory compliance (CBN, NDIC, AML/CFT). Identify gaps, red flags, and required actions. "
            "Return ONLY valid JSON."
        ),
        "legal": (
            "You are a legal counsel at 54Bank. Analyze the following banking document for legal risks, "
            "contractual enforceability, and documentation completeness. Return ONLY valid JSON."
        ),
    }
    instruction = perspective_instructions.get(
        perspective,
        "Analyze the following banking document. Return ONLY valid JSON."
    )
    return f"{instruction}\n\nDocument:\n{document_text[:8000]}"


def build_narrative_prompt(
    report_type: str,
    data_points: List[Dict[str, Any]],
    additional_context: Optional[str] = None,
) -> str:
    """Build a narrative generation prompt from real numeric data."""
    report_prompts = {
        "regulatory": (
            "You are a regulatory reporting specialist at 54Bank. "
            "Draft a narrative section for a regulatory submission to the CBN. "
            "Use ONLY the data points provided below. Cite each figure with its metric name. "
            "Never invent numbers. Structure: Executive Summary, Key Metrics, Risk Assessment, Compliance Status."
        ),
        "board": (
            "You are the Chief Risk Officer at 54Bank. "
            "Draft a board report narrative using ONLY the data points below. "
            "Cite each figure. Structure: Performance Overview, Portfolio Quality, Risk Metrics, Forward Outlook."
        ),
        "risk": (
            "You are a risk analyst at 54Bank. "
            "Draft a risk report narrative using ONLY the provided data. "
            "Cite each figure. Focus on credit risk, liquidity, and operational risk indicators."
        ),
        "compliance": (
            "You are a compliance manager at 54Bank. "
            "Draft a compliance narrative using ONLY the provided data. "
            "Cite each figure. Cover regulatory ratios, reporting status, and remedial actions."
        ),
        "quarterly": (
            "You are a financial reporting manager at 54Bank. "
            "Draft a quarterly performance narrative using ONLY the provided data. "
            "Cite each figure. Structure: Balance Sheet, Income, Portfolio, Operational Metrics."
        ),
    }
    prompt = report_prompts.get(report_type, report_prompts["regulatory"])
    citation_block = "Data Points (from 54Bank platform database):\n"
    for dp in data_points:
        citation_block += f"- {dp['metric']}: {dp['value']}\n"
    full = f"{prompt}\n\n{citation_block}"
    if additional_context:
        full += f"\n\nAdditional Context:\n{additional_context}"
    return full


def parse_ollama_chat_response(raw: Dict[str, Any]) -> str:
    """Extract assistant content from Ollama chat response."""
    return raw.get("message", {}).get("content", "").strip()


def parse_ollama_generate_response(raw: Dict[str, Any]) -> str:
    """Extract generated text from Ollama generate response."""
    return raw.get("response", "").strip()
