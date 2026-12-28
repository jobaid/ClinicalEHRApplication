// Helpers shared by the contract variance screens, the posting forms and the ledger. Kept apart
// from the components so React fast refresh keeps working on ContractVariance.jsx.

import { useCallback, useEffect, useMemo, useState } from "react";
import { api } from "./firebase/apiClient";

export const STATUS_META = {
  UNDERPAID: { label: "Underpaid", cls: "bg-rose-50 text-rose-700 border-rose-300", color: "#e11d48" },
  OVERPAID: { label: "Overpaid", cls: "bg-violet-50 text-violet-700 border-violet-300", color: "#7c3aed" },
  PAID_CORRECTLY: { label: "Paid correctly", cls: "bg-emerald-50 text-emerald-700 border-emerald-300", color: "#059669" },
  NO_CONTRACT_RATE: { label: "No contract rate", cls: "bg-amber-50 text-amber-800 border-amber-300", color: "#d97706" },
  DENIED: { label: "Denied", cls: "bg-slate-100 text-slate-600 border-slate-300", color: "#64748b" },
  BUNDLE_PENDING: { label: "Bundle pending", cls: "bg-sky-50 text-sky-700 border-sky-300", color: "#0284c7" },
};

export const WORK_STATUSES = [
  ["open", "Open"], ["appealed", "Appealed / payer contacted"], ["recovered", "Recovered"],
  ["corrected", "Corrected by payer"], ["written_off", "Written off"], ["ignored", "Ignored with reason"],
];
export const WORK_LABEL = Object.fromEntries(WORK_STATUSES);

export const cents = (c) => (c === null || c === undefined ? "—"
  : (c / 100).toLocaleString("en-US", { style: "currency", currency: "USD" }));
export const pct = (bp) => (bp === null || bp === undefined ? "—" : `${(bp / 100).toFixed(2)}%`);

// Fired after a payment check is saved, so open ledgers reload their badges.
export const VARIANCE_EVENT = "contract-variance-changed";

/** Records the check for postings already saved. Never throws: a failed check must not look like
 *  a failed payment, because the payment itself is already posted. */
export async function recordVariance(source, lines) {
  if (!lines?.length) return null;
  try {
    const res = await api("/api/contract-variance/record", { method: "POST", body: { source, lines } });
    window.dispatchEvent(new CustomEvent(VARIANCE_EVENT));
    return res;
  } catch (err) {
    console.warn("[contract variance] the payment check could not be saved:", err?.message);
    return { error: err?.message || "The payment check could not be saved." };
  }
}

/** Plans known for a payer (from its policies, rates and bundles), for plan pickers. */
export function usePlans(insuranceId) {
  const [state, setState] = useState({ id: "", plans: [] });
  useEffect(() => {
    if (!insuranceId) return undefined;
    let alive = true;
    api(`/api/contract-rates/plans?insuranceId=${encodeURIComponent(insuranceId)}`)
      .then((r) => { if (alive) setState({ id: insuranceId, plans: r.plans || [] }); })
      .catch(() => { if (alive) setState({ id: insuranceId, plans: [] }); });
    return () => { alive = false; };
  }, [insuranceId]);
  return insuranceId && state.id === insuranceId ? state.plans : [];
}

/** Current checks for a patient's lines, keyed by charge id. Reloads when `refreshKey` changes. */
export function useVarianceByPatient(patientId, refreshKey) {
  const [rows, setRows] = useState([]);
  const [error, setError] = useState("");
  const load = useCallback(() => {
    if (!patientId) return;
    api(`/api/contract-variance/by-patient/${encodeURIComponent(patientId)}`)
      .then((r) => { setRows(r.rows || []); setError(""); })
      .catch((err) => { setRows([]); setError(err?.status === 403 ? "" : (err?.message || "")); });
  }, [patientId]);
  useEffect(() => {
    const t = setTimeout(load, 250);
    return () => clearTimeout(t);
  }, [load, refreshKey]);
  useEffect(() => {
    window.addEventListener(VARIANCE_EVENT, load);
    return () => window.removeEventListener(VARIANCE_EVENT, load);
  }, [load]);
  const byCharge = useMemo(() => {
    const m = {};
    rows.forEach((r) => { (m[r.chargeId] = m[r.chargeId] || []).push(r); });
    return m;
  }, [rows]);
  return { rows, byCharge, error, reload: load };
}

/** The most telling check for a ledger line: an open problem first, then the latest. */
export function primaryVariance(list) {
  if (!list?.length) return null;
  const rank = { UNDERPAID: 0, OVERPAID: 1, NO_CONTRACT_RATE: 2, BUNDLE_PENDING: 3, DENIED: 4, PAID_CORRECTLY: 5 };
  return [...list].sort((a, b) => (rank[a.status] ?? 9) - (rank[b.status] ?? 9) || String(b.paymentDate).localeCompare(String(a.paymentDate)))[0];
}

export const LEDGER_FILTERS = [
  ["all", "All lines"], ["UNDERPAID", "Underpaid only"], ["OVERPAID", "Overpaid only"],
  ["PAID_CORRECTLY", "Paid correctly"], ["NO_CONTRACT_RATE", "No contract rate"],
];

export function ledgerFilterMatch(filter, list) {
  if (filter === "all") return true;
  return (list || []).some((r) => r.status === filter);
}
