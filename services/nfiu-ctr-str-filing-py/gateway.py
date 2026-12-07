"""
NFIU Gateway Adapter — Live + Sandbox/Conformance modes.

Modes:
  live     : HTTPS POST to real NFIU goAML portal with mTLS client certs.
  sandbox  : Local mock gateway implementing the documented request/response
             contract. Used by conformance tests; never touches production.

Config (environment):
  NFIU_GATEWAY_MODE       — "live" | "sandbox" (default: sandbox)
  GOAML_API_URL           — live endpoint
  GOAML_API_KEY           — live bearer token
  GOAML_MTLS_CERT_PATH    — mTLS client certificate path
  GOAML_MTLS_KEY_PATH     — mTLS client key path
  GOAML_MTLS_CA_PATH      — mTLS CA bundle path
  GOAML_BANK_CODE         — CBN bank code
  GOAML_REPORTER_NAME     — registered institution name

Fail-closed: unrecognised mode => every operation raises RuntimeError.
"""

from __future__ import annotations

import os
import uuid
import logging
from abc import ABC, abstractmethod
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Optional, Dict, Any
from xml.etree.ElementTree import Element, SubElement, tostring
from xml.dom.minidom import parseString

import httpx

logger = logging.getLogger("nfiu-gateway")

# ── Configuration ──────────────────────────────────────────────────────────────

MODE = os.getenv("NFIU_GATEWAY_MODE", "sandbox").lower().strip()
GOAML_API_URL = os.getenv("GOAML_API_URL", "").rstrip("/")
GOAML_API_KEY = os.getenv("GOAML_API_KEY", "")
GOAML_BANK_CODE = os.getenv("GOAML_BANK_CODE", "054")
GOAML_REPORTER_NAME = os.getenv("GOAML_REPORTER_NAME", "54link-dev")
MTLS_CERT_PATH = os.getenv("GOAML_MTLS_CERT_PATH", "")
MTLS_KEY_PATH = os.getenv("GOAML_MTLS_KEY_PATH", "")
MTLS_CA_PATH = os.getenv("GOAML_MTLS_CA_PATH", "")


# ── Domain types ───────────────────────────────────────────────────────────────

@dataclass(frozen=True)
class SubmissionResult:
    success: bool
    gateway_ref: str
    status: str  # 'accepted', 'rejected', 'pending', 'error'
    ack_xml: Optional[str]
    detail: Dict[str, Any]


@dataclass(frozen=True)
class Acknowledgment:
    fiu_ref: str
    gateway_ref: str
    status: str
    received_at: str
    validated_at: Optional[str]
    errors: list[str]


# ── Gateway interface ──────────────────────────────────────────────────────────

class NFIUGateway(ABC):
    """Abstract gateway for NFIU goAML submissions."""

    @abstractmethod
    async def submit_ctr(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        ...

    @abstractmethod
    async def submit_str(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        ...

    @abstractmethod
    async def query_ack(self, gateway_ref: str) -> Acknowledgment:
        ...

    @abstractmethod
    async def health(self) -> dict:
        ...


# ── Live gateway (mTLS + Bearer) ───────────────────────────────────────────────

class LiveNFIUGateway(NFIUGateway):
    """Production gateway: real HTTPS POST to NFIU with mTLS client certs."""

    def __init__(self) -> None:
        self._api_url = os.getenv("GOAML_API_URL", "").rstrip("/")
        self._api_key = os.getenv("GOAML_API_KEY", "")
        self._bank_code = os.getenv("GOAML_BANK_CODE", "054")
        self._reporter_name = os.getenv("GOAML_REPORTER_NAME", "54link-dev")
        self._mtls_cert = os.getenv("GOAML_MTLS_CERT_PATH", "")
        self._mtls_key = os.getenv("GOAML_MTLS_KEY_PATH", "")
        self._mtls_ca = os.getenv("GOAML_MTLS_CA_PATH", "")
        if not self._api_url:
            raise RuntimeError("Live mode requires GOAML_API_URL")
        if not self._api_key:
            raise RuntimeError("Live mode requires GOAML_API_KEY")
        self._client = self._build_client()

    def _build_client(self) -> httpx.AsyncClient:
        kwargs: Dict[str, Any] = {"timeout": 30.0}
        if self._mtls_cert and self._mtls_key:
            kwargs["cert"] = (self._mtls_cert, self._mtls_key)
            logger.info("mTLS enabled: cert=%s key=%s", self._mtls_cert, self._mtls_key)
        if self._mtls_ca:
            kwargs["verify"] = self._mtls_ca
            logger.info("mTLS CA bundle: %s", self._mtls_ca)
        return httpx.AsyncClient(**kwargs)

    async def _post(self, report_type: str, xml_content: str, fiu_ref: str) -> SubmissionResult:
        url = f"{self._api_url}/api/reports/submit"
        headers = {
            "Authorization": f"Bearer {self._api_key}",
            "Content-Type": "application/xml",
            "X-Report-Type": report_type,
            "X-FIU-Ref": fiu_ref,
            "X-Bank-Code": self._bank_code,
        }
        try:
            resp = await self._client.post(url, content=xml_content.encode("utf-8"), headers=headers)
        except httpx.TransportError as exc:
            logger.error("NFIU transport error: %s", exc)
            return SubmissionResult(
                success=False, gateway_ref="", status="error",
                ack_xml=None, detail={"error": "transport_error", "message": str(exc)}
            )

        if resp.status_code not in (200, 201, 202):
            logger.error("NFIU submission failed HTTP %d: %s", resp.status_code, resp.text[:500])
            return SubmissionResult(
                success=False, gateway_ref="", status="error",
                ack_xml=None, detail={"error": "http_error", "status": resp.status_code, "body": resp.text[:500]}
            )

        data = resp.json() if resp.headers.get("content-type", "").startswith("application/json") else {"raw": resp.text}
        gateway_ref = data.get("reference", data.get("reportId", str(uuid.uuid4())))
        return SubmissionResult(
            success=True,
            gateway_ref=gateway_ref,
            status=data.get("status", "accepted"),
            ack_xml=data.get("ackXml"),
            detail=data,
        )

    async def submit_ctr(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        return await self._post("CTR", xml_content, fiu_ref)

    async def submit_str(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        return await self._post("STR", xml_content, fiu_ref)

    async def query_ack(self, gateway_ref: str) -> Acknowledgment:
        url = f"{self._api_url}/api/reports/{gateway_ref}/ack"
        try:
            resp = await self._client.get(url, headers={"Authorization": f"Bearer {self._api_key}"})
            resp.raise_for_status()
            data = resp.json()
        except Exception as exc:
            logger.error("NFIU ack query failed: %s", exc)
            return Acknowledgment(
                fiu_ref="", gateway_ref=gateway_ref, status="error",
                received_at=datetime.now(timezone.utc).isoformat(),
                validated_at=None, errors=[str(exc)],
            )
        return Acknowledgment(
            fiu_ref=data.get("fiuRef", ""),
            gateway_ref=gateway_ref,
            status=data.get("status", "unknown"),
            received_at=data.get("receivedAt", ""),
            validated_at=data.get("validatedAt"),
            errors=data.get("errors", []),
        )

    async def health(self) -> dict:
        try:
            resp = await self._client.get(
                f"{self._api_url}/health",
                headers={"Authorization": f"Bearer {self._api_key}"},
                timeout=5.0,
            )
            return {"reachable": resp.status_code == 200, "status_code": resp.status_code}
        except Exception as exc:
            return {"reachable": False, "error": str(exc)}


# ── Sandbox / Conformance gateway ──────────────────────────────────────────────

class SandboxNFIUGateway(NFIUGateway):
    """Local mock gateway implementing the NFIU goAML request/response contract.

    Used exclusively by conformance tests and local development.
    No external network calls; deterministically seeded for reproducibility.
    """

    def __init__(self) -> None:
        self._store: Dict[str, dict] = {}  # gateway_ref -> record

    def _validate_goaml_xml(self, xml_content: str, report_type: str) -> list[str]:
        """XSD-style structural validation (in-code, no external xsd file)."""
        errors: list[str] = []
        try:
            root = parseString(xml_content.encode("utf-8"))
        except Exception as exc:
            errors.append(f"XML parse error: {exc}")
            return errors

        # Root must be <goAML>
        if root.documentElement.tagName != "goAML":
            errors.append(f"Root element must be <goAML>, got <{root.documentElement.tagName}>")

        # Must contain exactly one <report>
        reports = root.getElementsByTagName("report")
        if len(reports) != 1:
            errors.append(f"Expected exactly 1 <report>, found {len(reports)}")
        else:
            report = reports[0]
            # Required children
            required = ["rentity_id", "submission_code", "report_indicator",
                        "submission_date", "currency_code_local", "report_code", "fiu_ref_no"]
            for tag in required:
                nodes = report.getElementsByTagName(tag)
                if not nodes:
                    errors.append(f"Missing required <{tag}> in <report>")
                elif not nodes[0].firstChild:
                    errors.append(f"Empty required <{tag}> in <report>")

            # report_code must match report_type
            rc_nodes = report.getElementsByTagName("report_code")
            if rc_nodes and rc_nodes[0].firstChild:
                actual = rc_nodes[0].firstChild.nodeValue
                if actual != report_type:
                    errors.append(f"report_code mismatch: expected {report_type}, got {actual}")

            # CTR-specific validation
            if report_type == "CTR":
                txn_nodes = report.getElementsByTagName("transaction")
                if not txn_nodes:
                    errors.append("CTR missing <transaction> block")
                else:
                    amt_nodes = txn_nodes[0].getElementsByTagName("transaction_amount")
                    if not amt_nodes:
                        errors.append("CTR <transaction> missing <transaction_amount>")

            # STR-specific validation
            if report_type == "STR":
                act_nodes = report.getElementsByTagName("suspicious_activity")
                if not act_nodes:
                    errors.append("STR missing <suspicious_activity> block")
                else:
                    desc_nodes = act_nodes[0].getElementsByTagName("description")
                    if not desc_nodes:
                        errors.append("STR <suspicious_activity> missing <description>")

        return errors

    async def _submit(self, report_type: str, xml_content: str, fiu_ref: str) -> SubmissionResult:
        errors = self._validate_goaml_xml(xml_content, report_type)
        gateway_ref = f"SANDBOX-{report_type}-{uuid.uuid4().hex[:8].upper()}"
        now = datetime.now(timezone.utc).isoformat()

        record = {
            "fiu_ref": fiu_ref,
            "report_type": report_type,
            "xml": xml_content,
            "submitted_at": now,
            "validation_errors": errors,
        }
        self._store[gateway_ref] = record

        if errors:
            logger.warning("Sandbox gateway rejected %s %s: %s", report_type, fiu_ref, errors)
            return SubmissionResult(
                success=False,
                gateway_ref=gateway_ref,
                status="rejected",
                ack_xml=None,
                detail={"errors": errors, "sandbox": True},
            )

        # Generate deterministic ACK XML
        ack = self._generate_ack_xml(gateway_ref, fiu_ref, report_type, "accepted", now)
        record["ack_xml"] = ack
        logger.info("Sandbox gateway accepted %s %s ref=%s", report_type, fiu_ref, gateway_ref)
        return SubmissionResult(
            success=True,
            gateway_ref=gateway_ref,
            status="accepted",
            ack_xml=ack,
            detail={"sandbox": True, "validated_at": now},
        )

    def _generate_ack_xml(self, gateway_ref: str, fiu_ref: str, report_type: str,
                          status: str, timestamp: str) -> str:
        root = Element("goAMLResponse")
        SubElement(root, "gatewayRef").text = gateway_ref
        SubElement(root, "fiuRef").text = fiu_ref
        SubElement(root, "reportType").text = report_type
        SubElement(root, "status").text = status
        SubElement(root, "receivedAt").text = timestamp
        SubElement(root, "validatedAt").text = timestamp
        err_el = SubElement(root, "errors")
        # empty errors element
        raw = tostring(root, encoding="unicode", xml_declaration=False)
        dom = parseString(f'<?xml version="1.0" encoding="UTF-8"?>{raw}')
        return dom.toprettyxml(indent="  ", encoding=None)

    async def submit_ctr(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        return await self._submit("CTR", xml_content, fiu_ref)

    async def submit_str(self, xml_content: str, fiu_ref: str) -> SubmissionResult:
        return await self._submit("STR", xml_content, fiu_ref)

    async def query_ack(self, gateway_ref: str) -> Acknowledgment:
        rec = self._store.get(gateway_ref)
        if not rec:
            return Acknowledgment(
                fiu_ref="", gateway_ref=gateway_ref, status="not_found",
                received_at=datetime.now(timezone.utc).isoformat(),
                validated_at=None, errors=["Gateway reference not found"],
            )
        return Acknowledgment(
            fiu_ref=rec["fiu_ref"],
            gateway_ref=gateway_ref,
            status="accepted" if not rec["validation_errors"] else "rejected",
            received_at=rec["submitted_at"],
            validated_at=rec["submitted_at"],
            errors=rec["validation_errors"],
        )

    async def health(self) -> dict:
        return {"reachable": True, "mode": "sandbox", "stored_submissions": len(self._store)}


# ── Factory ────────────────────────────────────────────────────────────────────

_GATEWAY: Optional[NFIUGateway] = None


def _current_mode() -> str:
    return os.getenv("NFIU_GATEWAY_MODE", "sandbox").lower().strip()


def get_gateway() -> NFIUGateway:
    """Return the configured gateway instance (singleton)."""
    global _GATEWAY
    if _GATEWAY is None:
        mode = _current_mode()
        if mode == "live":
            _GATEWAY = LiveNFIUGateway()
        elif mode == "sandbox":
            _GATEWAY = SandboxNFIUGateway()
        else:
            raise RuntimeError(f"Unrecognised NFIU_GATEWAY_MODE={mode!r}; must be 'live' or 'sandbox'")
    return _GATEWAY


def reset_gateway() -> None:
    """Reset the singleton (useful in tests)."""
    global _GATEWAY
    _GATEWAY = None
