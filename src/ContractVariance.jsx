// Contracted-rate variance: the posting preview, the ledger badges and detail, and the Reports
// screens (Contract Performance dashboard, Contract Variance Report, Underpayment / Overpayment
// workqueue).
//
// Every figure here comes from the server in whole cents and is only formatted in the browser.
// Nothing on these screens changes a balance: the variance check is informational, and posting
// goes through the same paths it always did.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle, ChevronLeft, ChevronRight, Download, ExternalLink, FileSpreadsheet, FileText,
  History, Loader2, RefreshCw, X,
} from "lucide-react";
import {
  Bar, BarChart, CartesianGrid, ComposedChart, Legend, Line, ResponsiveContainer, Tooltip, XAxis, YAxis,
} from "recharts";
import { api, apiBlob } from "./firebase/apiClient";
import { STATUS_META, WORK_STATUSES, WORK_LABEL, cents, pct, usePlans } from "./contractVarianceUtils";

// ---------- shared ----------

const input = "w-full border border-slate-300 rounded-lg px-2.5 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-teal-500 focus:border-teal-500";
const primary = "text-sm rounded-lg px-3.5 py-2 bg-teal-600 text-white font-medium hover:bg-teal-700 disabled:opacity-50";
const plain = "text-sm rounded-lg px-3 py-1.5 border border-slate-200 text-slate-700 bg-white hover:bg-slate-50 disabled:opacity-50";

const units = (u) => (u === null || u === undefined ? "" : String(Number(u) / 100).replace(/\.0+$/, ""));

export function VarianceBadge({ row, size = "sm" }) {
  if (!row) return null;
  const meta = STATUS_META[row.status] || { label: row.status, cls: "bg-slate-100 text-slate-600 border-slate-300" };
  const pad = size === "xs" ? "px-1.5 py-0 text-[10px]" : "px-2 py-0.5 text-xs";
  return (
    <span className="inline-flex flex-wrap items-center gap-1">
      <span className={`inline-flex items-center rounded-full border font-medium ${pad} ${meta.cls}`}>
        {meta.label}
        {(row.status === "UNDERPAID" || row.status === "OVERPAID") && row.varianceCents != null && (
          <span className="ml-1 font-semibold">{cents(Math.abs(row.varianceCents))}</span>
        )}
      </span>
      {row.bundled && (
        <span className={`inline-flex items-center rounded-full border font-medium bg-sky-50 text-sky-700 border-sky-300 ${pad}`} title="Paid under a bundle rate">
          Bundled{row.bundleName ? `: ${row.bundleName}` : ""}
        </span>
      )}
      {row.shortageCents > 0 && (
        <span className={`inline-flex items-center rounded-full border font-medium bg-orange-50 text-orange-700 border-orange-300 ${pad}`}
          title="Paid plus patient responsibility is less than the allowed amount">
          Short {cents(row.shortageCents)}
        </span>
      )}
    </span>
  );
}

function Notice({ tone = "info", children }) {
  const cls = {
    info: "bg-slate-50 border-slate-200 text-slate-600", warn: "bg-amber-50 border-amber-200 text-amber-800",
    error: "bg-rose-50 border-rose-200 text-rose-700", ok: "bg-emerald-50 border-emerald-200 text-emerald-700",
  }[tone];
  return <div className={`text-xs border rounded-lg px-3 py-2 ${cls}`}>{children}</div>;
}

function Label({ children }) {
  return <span className="block text-[11px] font-medium text-slate-500 mb-0.5">{children}</span>;
}

function Drawer({ title, onClose, children }) {
  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-slate-900/30 print:hidden" onMouseDown={(e) => { if (e.target === e.currentTarget) onClose(); }}>
      <div className="w-full max-w-3xl h-full bg-white shadow-2xl overflow-y-auto" role="dialog" aria-label={title}>
        <div className="sticky top-0 bg-white border-b border-slate-200 px-5 py-3 flex items-center justify-between z-10">
          <h3 className="font-semibold text-slate-800">{title}</h3>
          <button onClick={onClose} className="text-slate-400 hover:text-slate-600" aria-label="Close"><X size={18} /></button>
        </div>
        <div className="p-5">{children}</div>
      </div>
    </div>
  );
}


// ---------- posting preview ----------

/** Live check shown in the manual posting form before the payment is saved. */
export function VariancePreviewPanel({ chargeId, payerName, paymentDate, amount, allowed, copay, coinsurance, deductible, writeoff, ignoreReason, onIgnoreReason }) {
  const [state, setState] = useState({ loading: false, data: null, error: "" });
  const ignore = ignoreReason !== null && ignoreReason !== undefined;
  const seq = useRef(0);
  useEffect(() => {
    if (!payerName || !chargeId) return undefined;
    const my = ++seq.current;
    const t = setTimeout(() => {
      setState((s) => ({ ...s, loading: true }));
      api("/api/contract-variance/preview", {
        method: "POST",
        body: { chargeId, payerName, paymentDate, paid: String(amount || 0), allowed: allowed === "" ? "" : String(allowed ?? ""),
          copay: String(copay || 0), coinsurance: String(coinsurance || 0), deductible: String(deductible || 0), adjustment: String(writeoff || 0) },
      }).then((data) => { if (my === seq.current) setState({ loading: false, data, error: "" }); })
        .catch((err) => { if (my === seq.current) setState({ loading: false, data: null, error: err?.status === 403 ? "" : (err?.message || "unavailable") }); });
    }, 350);
    return () => clearTimeout(t);
  }, [chargeId, payerName, paymentDate, amount, allowed, copay, coinsurance, deductible, writeoff]);

  // The "do not follow up" choice only means something while there is a variance to follow up.
  const needsFollowUp = Boolean(payerName && state.data?.needsFollowUp);
  useEffect(() => {
    if (!needsFollowUp && (!payerName || !state.loading) && ignore) onIgnoreReason?.(null);
  }, [needsFollowUp, payerName, state.loading, ignore, onIgnoreReason]);

  if (!payerName) return null;
  const d = state.data;
  return (
    <div className="mt-2 mb-3 rounded-lg border border-slate-200 bg-white">
      <div className="flex items-center justify-between px-3 py-2 border-b border-slate-100">
        <span className="text-xs font-semibold text-slate-600">Contract check</span>
        {state.loading ? <Loader2 size={13} className="animate-spin text-slate-400" /> : d && <VarianceBadge row={d} />}
      </div>
      {state.error && <div className="px-3 py-2 text-xs text-slate-400">The contract check is unavailable ({state.error}). Posting is not affected.</div>}
      {d && (
        <div className="px-3 py-2 text-xs text-slate-600 space-y-1.5">
          <div className="grid grid-cols-4 gap-2">
            <div><Label>Expected allowed</Label><span className="font-semibold text-slate-800">{cents(d.expectedCents)}</span></div>
            <div><Label>Payer allowed{d.allowedDerived ? " (paid + patient)" : ""}</Label><span className="font-semibold text-slate-800">{cents(d.allowedCents)}</span></div>
            <div><Label>Variance</Label>
              <span className={`font-semibold ${d.status === "UNDERPAID" ? "text-rose-700" : d.status === "OVERPAID" ? "text-violet-700" : "text-slate-800"}`}>
                {d.varianceCents == null ? "—" : `${cents(d.varianceCents)} (${pct(d.varianceBp)})`}
              </span></div>
            <div><Label>Expected adjustment</Label><span className="font-semibold text-slate-800">{cents(d.expectedAdjustmentCents)}</span></div>
          </div>
          {d.rate && <div>Rate used: <strong>{d.rate.summary}</strong>, effective {d.rate.effectiveStart}{d.rate.effectiveEnd ? ` to ${d.rate.effectiveEnd}` : " onward"}{d.plan ? ` · plan ${d.plan}` : ""}</div>}
          {d.bundled && <div>Bundle <strong>{d.bundleName}</strong> ({cents(d.bundleExpectedCents)} for the visit).</div>}
          {d.note && <div className={d.status === "NO_CONTRACT_RATE" ? "text-amber-800" : "text-slate-500"}>{d.note}</div>}
          {!d.payerMatched && <div className="text-amber-800">This payer is not in the insurance master list, so no contract can apply.</div>}
          {d.prior && (
            <div className="text-slate-500">
              Earlier from this payer on this line: paid {cents(d.prior.paidCents)}, allowed {cents(d.prior.allowedCents)}. Enter only the amounts on this EOB; they are added together.
            </div>
          )}
          {d.shortageCents > 0 && <Notice tone="warn">Paid plus patient responsibility is {cents(d.shortageCents)} less than the allowed amount.</Notice>}
          {d.needsFollowUp && (
            <div className="pt-1">
              <p className="text-slate-500">You can still post. A follow-up will open in Reports → Workqueue.</p>
              <label className="flex items-center gap-2 mt-1 cursor-pointer">
                <input type="checkbox" checked={ignore} onChange={(e) => onIgnoreReason?.(e.target.checked ? "" : null)} className="accent-teal-600" />
                <span>Do not follow up this variance</span>
              </label>
              {ignore && (
                <input className={`${input} mt-1`} placeholder="Reason (required, recorded with your name)" value={ignoreReason || ""}
                  onChange={(e) => onIgnoreReason?.(e.target.value)} />
              )}
            </div>
          )}
        </div>
      )}
    </div>
  );
}

// ---------- ledger ----------


// ---------- detail ----------

function Row({ label, value, strong, tone }) {
  return (
    <div className="flex justify-between py-1 border-b border-slate-100 last:border-0 text-sm">
      <span className="text-slate-500">{label}</span>
      <span className={`${strong ? "font-semibold" : ""} ${tone || "text-slate-800"}`}>{value}</span>
    </div>
  );
}

export function VarianceDetail({ id, onClose, onOpenPatient, canWork, onChanged }) {
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [users, setUsers] = useState([]);
  const [form, setForm] = useState(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState(null);
  const load = useCallback(() => {
    api(`/api/contract-variance/${encodeURIComponent(id)}`).then((d) => {
      setData(d);
      const r = d.row;
      setForm({ workStatus: r.workStatus || "", assignedTo: r.assignedTo || "", followUp: r.followUp || "", appealRef: r.appealRef || "",
        recoveredAmount: ((r.recoveredCents || 0) / 100).toFixed(2), recoveredDate: r.recoveredDate || "", note: "" });
    }).catch((e) => setError(e?.message || "Could not load this line."));
  }, [id]);
  useEffect(load, [load]);
  useEffect(() => { if (canWork) api("/api/contract-variance/assignees").then((r) => setUsers(r.users || [])).catch(() => {}); }, [canWork]);

  async function save(extra) {
    setBusy(true); setMsg(null);
    try {
      const r = data.row;
      const body = extra || {
        workStatus: form.workStatus || undefined, assignedTo: form.assignedTo, followUp: form.followUp, appealRef: form.appealRef,
        recoveredAmount: form.recoveredAmount, recoveredDate: form.recoveredDate, note: form.note,
      };
      if (!extra && !form.workStatus && r.workStatus == null) delete body.workStatus;
      const res = await api(`/api/contract-variance/${encodeURIComponent(r.id)}`, { method: "PATCH", body });
      setMsg({ ok: true, text: "Saved." });
      onChanged?.();
      if (res?.row && res.row.id !== r.id) { onClose(res.row.id); return; }
      load();
    } catch (e) {
      setMsg({ ok: false, text: e?.message || "Could not save." });
    }
    setBusy(false);
  }

  if (error) return <Drawer title="Payment check" onClose={() => onClose()}><Notice tone="error">{error}</Notice></Drawer>;
  if (!data) return <Drawer title="Payment check" onClose={() => onClose()}><Loader2 className="animate-spin text-slate-400" /></Drawer>;
  const r = data.row;
  const snap = r.rateSnapshot || {};
  const current = !r.supersededBy;
  return (
    <Drawer title={`Payment check · ${r.cpt}${r.modifier ? `-${r.modifier}` : ""} · DOS ${r.dos}`} onClose={() => onClose()}>
      <div className="flex flex-wrap items-center justify-between gap-2 mb-4">
        <div className="text-sm text-slate-600">
          <div className="font-medium text-slate-800">{r.patientName || r.patientId} <span className="text-slate-400 font-normal">({r.patientId})</span></div>
          <div>{r.payerName}{r.planName ? ` · ${r.planName}` : ""} · claim {r.claimId || r.chargeId} · {r.provider}</div>
        </div>
        <VarianceBadge row={r} />
      </div>
      {!current && <Notice tone="warn">A later payment replaced this check. The current figures are on the newest entry in the history below.</Notice>}
      {r.isDemo && <div className="mb-3"><Notice tone="warn">DEMO DATA — not a real patient.</Notice></div>}
      <div className="flex gap-2 mb-4">
        {onOpenPatient && <button className={plain} onClick={() => onOpenPatient(r.patientId)}><ExternalLink size={13} className="inline mr-1" />Open patient ledger</button>}
      </div>

      <div className="grid md:grid-cols-2 gap-5">
        <div>
          <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1">Calculation</h4>
          <Row label="Billed" value={cents(r.billedCents)} />
          <Row label={`Units`} value={units(r.unitsX100)} />
          <Row label="Expected allowed (contract)" value={cents(r.expectedCents)} strong />
          <Row label={`Payer allowed${r.allowedDerived ? " (paid + patient resp.)" : ""}`} value={cents(r.allowedCents)} strong />
          <Row label="Paid by payer" value={cents(r.paidCents)} />
          <Row label="Deductible" value={cents(r.deductibleCents)} />
          <Row label="Copay" value={cents(r.copayCents)} />
          <Row label="Coinsurance" value={cents(r.coinsuranceCents)} />
          <Row label="Patient responsibility" value={cents(r.patientRespCents)} />
          <Row label="Adjustment posted" value={cents(r.adjustmentCents)} />
          <Row label="Expected adjustment (billed − expected)" value={cents(r.expectedAdjustmentCents)} />
          <Row label="Variance (allowed − expected)" value={r.varianceCents == null ? "—" : `${cents(r.varianceCents)} (${pct(r.varianceBp)})`} strong
            tone={r.status === "UNDERPAID" ? "text-rose-700" : r.status === "OVERPAID" ? "text-violet-700" : undefined} />
          {r.shortageCents > 0 && <Row label="Payment shortage" value={cents(r.shortageCents)} tone="text-orange-700" strong />}
          <p className="text-[11px] text-slate-400 mt-1">Tolerance at calculation: {snap.toleranceAmount ? `$${snap.toleranceAmount}` : "—"}{snap.tolerancePercent && snap.tolerancePercent !== "0.00" ? ` or ${snap.tolerancePercent}%` : ""}. Calculated {String(r.calculatedAt || "").slice(0, 16).replace("T", " ")}.</p>
        </div>
        <div>
          <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1">Contract used</h4>
          {snap.rate && !r.bundled && (
            <div className="text-sm text-slate-700 mb-2">
              <div className="font-medium">{snap.rate.summary}</div>
              <div className="text-xs text-slate-500">Effective {snap.rate.effectiveStart}{snap.rate.effectiveEnd ? ` to ${snap.rate.effectiveEnd}` : " onward"} · plan {snap.rate.planName || "all plans"}{snap.rate.modifier ? ` · modifier ${snap.rate.modifier}` : ""}</div>
            </div>
          )}
          {snap.bundle && r.bundled && (
            <div className="text-sm text-slate-700 mb-2">
              <div className="font-medium">Bundle {snap.bundle.name}: ${snap.bundle.amount}</div>
              <div className="text-xs text-slate-500">Effective {snap.bundle.effectiveStart}{snap.bundle.effectiveEnd ? ` to ${snap.bundle.effectiveEnd}` : " onward"} · {(snap.bundle.items || []).map((i) => `${i.cpt}${i.required ? "" : " (optional)"}`).join(", ")}</div>
            </div>
          )}
          {!snap.rate && !snap.bundle && <p className="text-sm text-amber-800 mb-2">No contracted rate found for this plan/CPT.</p>}
          {r.note && <p className="text-xs text-slate-500 mb-2">{r.note}</p>}
          {r.denialReason && <p className="text-xs text-slate-600 mb-2">Denial: {r.denialReason}</p>}
          <h4 className="text-xs font-semibold text-slate-400 uppercase mt-3 mb-1">Payment</h4>
          <Row label="Payment date" value={r.paymentDate || "—"} />
          <Row label="Check / EFT" value={r.reference || "—"} />
          <Row label="Source" value={r.source === "era" ? "835 ERA" : r.source === "backfill" ? "Earlier payment (checked later)" : "Manual posting"} />
          <Row label="Batch" value={r.batchId || "—"} />
          {r.postingNote && <Row label="Posting note" value={r.postingNote} />}
        </div>
      </div>

      {data.siblings?.length > 0 && (
        <div className="mt-5">
          <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1">Lines in the bundle</h4>
          <table className="w-full text-xs">
            <thead><tr className="text-left text-slate-500 border-b"><th className="py-1">CPT</th><th className="text-right">Billed</th><th className="text-right">Share of bundle</th><th className="text-right">Allowed</th><th className="text-right">Paid</th><th className="text-right">Variance</th></tr></thead>
            <tbody>
              {data.siblings.map((s) => (
                <tr key={s.id} className="border-b border-slate-100"><td className="py-1">{s.cpt}</td><td className="text-right">{cents(s.billedCents)}</td><td className="text-right">{cents(s.expectedCents)}</td><td className="text-right">{cents(s.allowedCents)}</td><td className="text-right">{cents(s.paidCents)}</td><td className="text-right">{cents(s.varianceCents)}</td></tr>
              ))}
              <tr className="font-semibold"><td className="py-1">Total</td>
                <td className="text-right">{cents(data.siblings.reduce((a, s) => a + s.billedCents, 0))}</td>
                <td className="text-right">{cents(data.siblings.reduce((a, s) => a + (s.expectedCents || 0), 0))}</td>
                <td className="text-right">{cents(data.siblings.reduce((a, s) => a + (s.allowedCents || 0), 0))}</td>
                <td className="text-right">{cents(data.siblings.reduce((a, s) => a + s.paidCents, 0))}</td>
                <td className="text-right">{cents(data.siblings.reduce((a, s) => a + (s.varianceCents || 0), 0))}</td></tr>
            </tbody>
          </table>
        </div>
      )}

      <div className="mt-5">
        <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1">Payments and adjustments on this line (EOB / 835)</h4>
        <table className="w-full text-xs">
          <thead><tr className="text-left text-slate-500 border-b"><th className="py-1 pr-2">Date</th><th className="pr-2">Type</th><th className="pr-2">Payer</th><th className="pr-2">Check / EFT</th><th className="text-right pr-3">Amount</th><th className="text-right pr-3">Allowed</th><th></th></tr></thead>
          <tbody>
            {(data.payments || []).map((p) => (
              <tr key={p.id} className="border-b border-slate-100">
                <td className="py-1 pr-2 whitespace-nowrap">{p.date}</td><td className="pr-2">{p.type}</td><td className="pr-2">{p.payer}</td><td className="pr-2">{p.checkNumber}</td>
                <td className="text-right pr-3">{cents(p.amountCents - (p.debitedCents || 0))}</td>
                <td className="text-right pr-3">{p.allowed !== "" && p.allowed != null && !Number.isNaN(Number(p.allowed)) ? cents(Math.round(Number(p.allowed) * 100)) : ""}</td>
                <td className="text-right">
                  {p.isPayment && (p.checked ? <span className="text-slate-400">checked</span>
                    : canWork && current ? <button className="text-teal-700 hover:underline" disabled={busy} onClick={() => save({ linkPostingId: p.id, note: "Linked from the payment check" })}>Link this payment</button>
                      : <span className="text-slate-400">not checked</span>)}
                </td>
              </tr>
            ))}
            {!data.payments?.length && <tr><td colSpan={7} className="py-2 text-slate-400">No payments on file.</td></tr>}
          </tbody>
        </table>
      </div>

      {canWork && current && form && (
        <div className="mt-5 border border-slate-200 rounded-lg p-3">
          <h4 className="text-xs font-semibold text-slate-500 uppercase mb-2">Follow-up</h4>
          <div className="grid md:grid-cols-3 gap-2">
            <label><Label>Status</Label>
              <select className={input} value={form.workStatus} onChange={(e) => setForm({ ...form, workStatus: e.target.value })}>
                <option value="">Not in the workqueue</option>
                {WORK_STATUSES.map(([k, l]) => <option key={k} value={k}>{l}</option>)}
              </select></label>
            <label><Label>Assigned to</Label>
              <select className={input} value={form.assignedTo} onChange={(e) => setForm({ ...form, assignedTo: e.target.value })}>
                <option value="">Unassigned</option>
                {users.map((u) => <option key={u.id} value={u.id}>{u.name}</option>)}
              </select></label>
            <label><Label>Follow-up date</Label><input type="date" className={input} value={form.followUp} onChange={(e) => setForm({ ...form, followUp: e.target.value })} /></label>
            <label><Label>Appeal / reference</Label><input className={input} value={form.appealRef} onChange={(e) => setForm({ ...form, appealRef: e.target.value })} /></label>
            <label><Label>Recovered amount</Label><input className={input} inputMode="decimal" value={form.recoveredAmount} onChange={(e) => setForm({ ...form, recoveredAmount: e.target.value })} /></label>
            <label><Label>Recovered date</Label><input type="date" className={input} value={form.recoveredDate} onChange={(e) => setForm({ ...form, recoveredDate: e.target.value })} /></label>
          </div>
          <label className="block mt-2"><Label>Note {(form.workStatus === "ignored" || form.workStatus === "written_off") && form.workStatus !== (r.workStatus || "") ? "(reason required)" : ""}</Label>
            <textarea className={`${input} h-16`} value={form.note} onChange={(e) => setForm({ ...form, note: e.target.value })} /></label>
          {r.workNote && <p className="text-[11px] text-slate-400 mt-1">Last note: {r.workNote}</p>}
          <div className="flex items-center gap-2 mt-2">
            <button className={primary} disabled={busy} onClick={() => save()}>Save follow-up</button>
            {msg && <span className={`text-xs ${msg.ok ? "text-emerald-700" : "text-rose-700"}`}>{msg.text}</span>}
          </div>
        </div>
      )}

      <div className="mt-5 grid md:grid-cols-2 gap-5">
        <div>
          <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1 flex items-center gap-1"><History size={12} /> Activity</h4>
          <ul className="text-xs space-y-1.5">
            {(data.events || []).map((e, i) => (
              <li key={i} className="border-l-2 border-slate-200 pl-2">
                <div className="text-slate-400">{String(e.at).slice(0, 16).replace("T", " ")} · {e.by}</div>
                <div className="text-slate-700"><strong>{e.action}</strong>{e.from || e.to ? `: ${e.from || "—"} → ${e.to || "—"}` : ""}</div>
                {e.note && <div className="text-slate-500">{e.note}</div>}
              </li>
            ))}
          </ul>
        </div>
        <div>
          <h4 className="text-xs font-semibold text-slate-400 uppercase mb-1">Payments from this payer, oldest first</h4>
          <ul className="text-xs space-y-1">
            {(data.history || []).map((h) => (
              <li key={h.id} className={h.id === r.id ? "font-semibold" : ""}>
                <button className="hover:underline text-left" onClick={() => h.id !== r.id && onClose(h.id)}>
                  {h.paymentDate} · paid {cents(h.paidCents)} · {STATUS_META[h.status]?.label || h.status}{h.supersededBy ? " (replaced)" : " (current)"}
                </button>
              </li>
            ))}
          </ul>
        </div>
      </div>
    </Drawer>
  );
}

// ---------- ERA summary ----------

export function EraVarianceSummary({ result }) {
  if (!result) return null;
  if (result.error) return <div className="mt-3"><Notice tone="warn">Payments were posted, but the contract check could not be saved: {result.error}</Notice></div>;
  const s = result.summary || {};
  const c = s.counts || {};
  return (
    <div className="mt-3 border border-slate-200 rounded-lg p-3 bg-white">
      <div className="text-sm font-medium text-slate-700 mb-2">Contract check for this remittance</div>
      <div className="flex flex-wrap gap-2 text-xs">
        {Object.entries(STATUS_META).map(([k, m]) => c[k] ? <span key={k} className={`px-2 py-0.5 border rounded-full ${m.cls}`}>{m.label}: {c[k]}</span> : null)}
        {c.BUNDLED ? <span className="px-2 py-0.5 border rounded-full bg-sky-50 text-sky-700 border-sky-300">Bundled: {c.BUNDLED}</span> : null}
        {s.failed ? <span className="px-2 py-0.5 border rounded-full bg-slate-100 text-slate-600">Not checked: {s.failed}</span> : null}
      </div>
      <div className="grid grid-cols-3 gap-3 mt-2 text-sm">
        <div><Label>Total underpayment</Label><span className="font-semibold text-rose-700">{cents(s.underpaymentCents)}</span></div>
        <div><Label>Total overpayment</Label><span className="font-semibold text-violet-700">{cents(s.overpaymentCents)}</span></div>
        <div><Label>Payment shortage</Label><span className="font-semibold text-orange-700">{cents(s.shortageCents)}</span></div>
      </div>
      {(c.UNDERPAID || c.OVERPAID) ? <p className="text-xs text-slate-500 mt-2">Variances are in Reports → Workqueue.</p> : null}
    </div>
  );
}

// ---------- filters ----------

const EMPTY_FILTERS = { dateType: "dos", from: "", to: "", insuranceId: "", plan: "", provider: "", cpt: "", patientId: "", claimId: "", status: "", minVariance: "", batchId: "", aging: "", demo: "" };

function toQuery(filters, extra = {}) {
  const q = new URLSearchParams();
  Object.entries({ ...filters, ...extra }).forEach(([k, v]) => { if (v !== "" && v !== undefined && v !== null) q.set(k, v); });
  return q.toString();
}

const STATUS_OPTIONS = [
  ["", "All statuses"], ["UNDERPAID", "Underpaid"], ["OVERPAID", "Overpaid"], ["PAID_CORRECTLY", "Paid correctly"],
  ["NO_CONTRACT_RATE", "No contract rate"], ["BUNDLED", "Bundled"], ["DENIED", "Denied"], ["BUNDLE_PENDING", "Bundle pending"],
  ["SHORTAGE", "Payment shortage"], ["OPEN", "Follow-up: open"], ["APPEALED", "Follow-up: appealed"], ["RECOVERED", "Follow-up: recovered"],
  ["CORRECTED", "Follow-up: corrected by payer"], ["WRITTEN_OFF", "Follow-up: written off"], ["IGNORED", "Follow-up: ignored"],
];

// Rendered with key={JSON.stringify(filters)} so the draft starts again from the applied filters
// whenever they change from outside (a drill-down, a subtotal click).
function Filters({ filters, setFilters, insurers, showStatus = true, compact }) {
  const [draft, setDraft] = useState(filters);
  const plans = usePlans(draft.insuranceId);
  const set = (k) => (e) => setDraft({ ...draft, [k]: e.target.value });
  return (
    <form className="bg-white border border-slate-200 rounded-xl p-3 mb-4" onSubmit={(e) => { e.preventDefault(); setFilters(draft); }}>
      <div className="grid grid-cols-2 md:grid-cols-6 gap-2">
        <label><Label>Date type</Label>
          <select className={input} value={draft.dateType} onChange={set("dateType")}><option value="dos">Date of service</option><option value="payment">Payment date</option></select></label>
        <label><Label>From</Label><input type="date" className={input} value={draft.from} onChange={set("from")} /></label>
        <label><Label>To</Label><input type="date" className={input} value={draft.to} onChange={set("to")} /></label>
        <label><Label>Payer</Label>
          <select className={input} value={draft.insuranceId} onChange={(e) => setDraft({ ...draft, insuranceId: e.target.value, plan: "" })}>
            <option value="">All payers</option>
            {insurers.map((i) => <option key={i.id} value={i.id}>{i.name}</option>)}
          </select></label>
        <label><Label>Plan</Label>
          <input className={input} list="cv-plans" value={draft.plan} onChange={set("plan")} placeholder="All plans" />
          <datalist id="cv-plans">{plans.map((p) => <option key={p} value={p} />)}</datalist></label>
        {showStatus && (
          <label><Label>Status</Label>
            <select className={input} value={draft.status} onChange={set("status")}>{STATUS_OPTIONS.map(([k, l]) => <option key={k} value={k}>{l}</option>)}</select></label>
        )}
        {!compact && <>
          <label><Label>Provider (name or NPI)</Label><input className={input} value={draft.provider} onChange={set("provider")} /></label>
          <label><Label>CPT / HCPCS</Label><input className={input} value={draft.cpt} onChange={set("cpt")} /></label>
          <label><Label>Patient account</Label><input className={input} value={draft.patientId} onChange={set("patientId")} /></label>
          <label><Label>Claim #</Label><input className={input} value={draft.claimId} onChange={set("claimId")} /></label>
          <label><Label>Minimum variance ($)</Label><input className={input} inputMode="decimal" value={draft.minVariance} onChange={set("minVariance")} /></label>
          <label><Label>Batch</Label><input className={input} value={draft.batchId} onChange={set("batchId")} /></label>
        </>}
        {compact && <label><Label>Provider (name or NPI)</Label><input className={input} value={draft.provider} onChange={set("provider")} /></label>}
        {compact && <label><Label>CPT / HCPCS</Label><input className={input} value={draft.cpt} onChange={set("cpt")} /></label>}
      </div>
      <div className="flex items-center gap-2 mt-2">
        <button type="submit" className={primary}>Apply filters</button>
        <button type="button" className={plain} onClick={() => { setDraft(EMPTY_FILTERS); setFilters(EMPTY_FILTERS); }}>Clear</button>
        <label className="ml-auto text-xs text-slate-500 flex items-center gap-1">Demo data
          <select className="border border-slate-200 rounded px-1 py-0.5 text-xs" value={draft.demo} onChange={set("demo")}>
            <option value="">Default</option><option value="exclude">Hide</option><option value="only">Only demo</option><option value="include">Include</option>
          </select></label>
      </div>
      {filters.aging && <p className="text-xs text-slate-500 mt-1">Showing open underpayments in aging bucket {["", "0-30", "31-60", "61-90", "90+"][Number(filters.aging)]} days. <button type="button" className="text-teal-700 underline" onClick={() => setFilters({ ...filters, aging: "" })}>Remove</button></p>}
    </form>
  );
}

function ExportButtons({ kind, filters, extra }) {
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  async function run(format) {
    setBusy(format); setErr("");
    try {
      const { blob, filename } = await apiBlob(`/api/contract-variance/export?${toQuery(filters, { ...extra, format, kind })}`, { method: "GET" });
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url; a.download = filename; document.body.appendChild(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 10000);
    } catch (e) { setErr(e?.message || "Export failed."); }
    setBusy("");
  }
  return (
    <div className="flex items-center gap-1.5">
      {[["xlsx", "Excel", FileSpreadsheet], ["csv", "CSV", Download], ["pdf", "PDF", FileText]].map(([f, l, Icon]) => (
        <button key={f} className={plain} disabled={!!busy} onClick={() => run(f)}>
          {busy === f ? <Loader2 size={13} className="inline animate-spin mr-1" /> : <Icon size={13} className="inline mr-1" />}{l}
        </button>
      ))}
      {err && <span className="text-xs text-rose-700 max-w-xs">{err}</span>}
    </div>
  );
}

// ---------- dashboard ----------

function Kpi({ label, value, tone, onClick, sub }) {
  const t = { rose: "border-rose-200 bg-rose-50", violet: "border-violet-200 bg-violet-50", green: "border-emerald-200 bg-emerald-50", amber: "border-amber-200 bg-amber-50" }[tone] || "border-slate-200 bg-white";
  return (
    <button type="button" onClick={onClick} disabled={!onClick} className={`text-left border rounded-xl px-3 py-2.5 ${t} ${onClick ? "hover:shadow-sm cursor-pointer" : "cursor-default"}`}>
      <div className="text-[11px] text-slate-500">{label}</div>
      <div className="text-lg font-semibold text-slate-800">{value}</div>
      {sub && <div className="text-[11px] text-slate-400">{sub}</div>}
    </button>
  );
}

const dollars = (c) => Math.round(c) / 100;

function Dashboard({ filters, setFilters, insurers, onDrill }) {
  const key = toQuery(filters);
  const [res, setRes] = useState({ key: null });
  useEffect(() => {
    let alive = true;
    api(`/api/contract-variance/dashboard?${key}`)
      .then((d) => { if (alive) setRes({ key, data: d }); })
      .catch((e) => { if (alive) setRes({ key, error: e?.message || "Could not load." }); });
    return () => { alive = false; };
  }, [key]);
  const data = res.key === key ? res.data : null;
  const error = res.key === key ? res.error : "";
  const drill = (extra) => onDrill({ ...filters, ...extra });
  const t = data?.totals;
  return (
    <div>
      <Filters key={key} filters={filters} setFilters={setFilters} insurers={insurers} showStatus={false} compact />
      <div className="flex items-center justify-between mb-3">
        <p className="text-xs text-slate-500">{data?.filters?.join(" · ")}</p>
        <ExportButtons kind="dashboard" filters={filters} />
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      {!data && !error && <Loader2 className="animate-spin text-slate-400" />}
      {t && (
        <>
          <div className="grid grid-cols-2 md:grid-cols-4 lg:grid-cols-6 gap-2 mb-4">
            <Kpi label="Total expected" value={cents(t.expectedCents)} onClick={() => drill({})} />
            <Kpi label="Total allowed" value={cents(t.allowedCents)} onClick={() => drill({})} />
            <Kpi label="Total paid" value={cents(t.paidCents)} onClick={() => drill({})} />
            <Kpi label="Patient responsibility" value={cents(t.patientRespCents)} onClick={() => drill({})} />
            <Kpi label="Total underpayment" value={cents(t.underpaymentCents)} tone="rose" onClick={() => drill({ status: "UNDERPAID" })} sub={`${t.underpaidLines} lines · ${t.underpaidClaims} claims`} />
            <Kpi label="Total overpayment" value={cents(t.overpaymentCents)} tone="violet" onClick={() => drill({ status: "OVERPAID" })} sub={`${t.overpaidLines} lines · ${t.overpaidClaims} claims`} />
            <Kpi label="Paid correctly" value={`${t.correctLines} (${pct(t.correctPercentBp)})`} tone="green" onClick={() => drill({ status: "PAID_CORRECTLY" })} sub={`of ${t.comparedLines} lines with a contract`} />
            <Kpi label="No contract rate" value={t.noRateLines} tone="amber" onClick={() => drill({ status: "NO_CONTRACT_RATE" })} />
            <Kpi label="Open underpayment to recover" value={cents(t.openUnderpaymentCents)} tone="rose" onClick={() => drill({ status: "OPEN" })} />
            <Kpi label="Recovered" value={cents(t.recoveredCents)} tone="green" onClick={() => drill({ status: "RECOVERED" })} />
            <Kpi label="Payment shortage" value={cents(t.shortageCents)} onClick={() => drill({ status: "SHORTAGE" })} />
            <Kpi label="Lines checked" value={`${t.lines}`} sub={`${t.claims} claims · ${t.deniedLines} denied`} onClick={() => drill({})} />
          </div>
          <div className="grid lg:grid-cols-2 gap-4">
            <ChartCard title="Underpayment by payer / plan" data={data.byPayerPlan.slice(0, 10).map((g) => ({ name: `${g.label}${g.sub ? ` · ${g.sub}` : ""}`, under: dollars(g.totals.underpaymentCents), over: dollars(g.totals.overpaymentCents), drill: g.drill }))} onBar={(d) => drill(d.drill)} />
            <ChartCard title="Underpayment by CPT" data={data.byCpt.slice(0, 10).map((g) => ({ name: g.label, under: dollars(g.totals.underpaymentCents), over: dollars(g.totals.overpaymentCents), drill: g.drill }))} onBar={(d) => drill(d.drill)} />
            <ChartCard title="Underpayment by provider" data={data.byProvider.slice(0, 10).map((g) => ({ name: g.label || "(none)", under: dollars(g.totals.underpaymentCents), over: dollars(g.totals.overpaymentCents), drill: g.drill }))} onBar={(d) => drill(d.drill)} />
            <div className="bg-white border border-slate-200 rounded-xl p-3">
              <h3 className="text-sm font-medium text-slate-700 mb-2">Monthly: expected, allowed and paid</h3>
              <ResponsiveContainer width="100%" height={230}>
                <ComposedChart data={data.monthly.map((g) => ({ name: g.label, expected: dollars(g.totals.expectedCents), allowed: dollars(g.totals.allowedCents), paid: dollars(g.totals.paidCents), under: dollars(g.totals.underpaymentCents), drill: g.drill }))}
                  onClick={(e) => e?.activePayload?.[0] && drill(e.activePayload[0].payload.drill)}>
                  <CartesianGrid strokeDasharray="3 3" stroke="#e2e8f0" vertical={false} />
                  <XAxis dataKey="name" tick={{ fontSize: 11 }} /><YAxis tick={{ fontSize: 11 }} />
                  <Tooltip formatter={(v) => `$${Number(v).toLocaleString("en-US", { minimumFractionDigits: 2 })}`} /><Legend />
                  <Bar dataKey="expected" name="Expected" fill="#94a3b8" /><Bar dataKey="allowed" name="Allowed" fill="#0d9488" /><Bar dataKey="paid" name="Paid" fill="#0284c7" />
                  <Line dataKey="under" name="Underpayment" stroke="#e11d48" strokeWidth={2} />
                </ComposedChart>
              </ResponsiveContainer>
            </div>
            <div className="bg-white border border-slate-200 rounded-xl p-3">
              <h3 className="text-sm font-medium text-slate-700 mb-2">Open underpayment aging (days since payment)</h3>
              <ResponsiveContainer width="100%" height={200}>
                <BarChart data={data.aging.map((a) => ({ name: a.label, amount: dollars(a.cents), lines: a.lines, drill: a.drill }))}>
                  <CartesianGrid strokeDasharray="3 3" stroke="#e2e8f0" vertical={false} />
                  <XAxis dataKey="name" tick={{ fontSize: 11 }} /><YAxis tick={{ fontSize: 11 }} />
                  <Tooltip formatter={(v, n) => (n === "amount" ? `$${Number(v).toFixed(2)}` : v)} />
                  <Bar dataKey="amount" name="To recover" fill="#e11d48" cursor="pointer" onClick={(d) => drill(d.drill || d.payload?.drill)} />
                </BarChart>
              </ResponsiveContainer>
            </div>
            <div className="bg-white border border-slate-200 rounded-xl p-3">
              <h3 className="text-sm font-medium text-slate-700 mb-2">Top underpaying plans</h3>
              <table className="w-full text-xs">
                <thead><tr className="text-left text-slate-500 border-b"><th className="py-1">Payer</th><th>Plan</th><th className="text-right">Lines</th><th className="text-right">Underpaid</th><th className="text-right">Correct</th></tr></thead>
                <tbody>
                  {data.topPlans.map((g) => (
                    <tr key={g.key} className="border-b border-slate-100 hover:bg-slate-50 cursor-pointer" onClick={() => drill({ ...g.drill, status: "UNDERPAID" })}>
                      <td className="py-1">{g.label}</td><td>{g.sub}</td><td className="text-right">{g.totals.underpaidLines}</td>
                      <td className="text-right text-rose-700 font-medium">{cents(g.totals.underpaymentCents)}</td><td className="text-right">{pct(g.totals.correctPercentBp)}</td>
                    </tr>
                  ))}
                  {!data.topPlans.length && <tr><td colSpan={5} className="py-2 text-slate-400">No underpayments in this period.</td></tr>}
                </tbody>
              </table>
            </div>
          </div>
        </>
      )}
    </div>
  );
}

function ChartCard({ title, data, onBar }) {
  return (
    <div className="bg-white border border-slate-200 rounded-xl p-3">
      <h3 className="text-sm font-medium text-slate-700 mb-2">{title}</h3>
      {data.length === 0 ? <p className="text-xs text-slate-400 py-8 text-center">Nothing to show for these filters.</p> : (
        <ResponsiveContainer width="100%" height={Math.max(160, data.length * 26 + 40)}>
          <BarChart data={data} layout="vertical" margin={{ left: 10 }}>
            <CartesianGrid strokeDasharray="3 3" stroke="#e2e8f0" horizontal={false} />
            <XAxis type="number" tick={{ fontSize: 11 }} /><YAxis type="category" dataKey="name" width={150} tick={{ fontSize: 10 }} />
            <Tooltip formatter={(v) => `$${Number(v).toFixed(2)}`} /><Legend />
            <Bar dataKey="under" name="Underpayment" fill="#e11d48" cursor="pointer" onClick={(d) => onBar(d.payload || d)} />
            <Bar dataKey="over" name="Overpayment" fill="#7c3aed" cursor="pointer" onClick={(d) => onBar(d.payload || d)} />
          </BarChart>
        </ResponsiveContainer>
      )}
    </div>
  );
}

// ---------- report ----------

const REPORT_COLUMNS = [
  ["paymentDate", "Paid on"], ["dos", "DOS"], ["patient", "Patient"], ["claim", "Claim #"], ["payer", "Payer / plan"],
  ["provider", "Provider"], ["cpt", "CPT"], [null, "Units"], ["billed", "Billed"], ["expected", "Expected"], ["allowed", "Allowed"],
  ["paid", "Paid"], ["patientResp", "Pt resp"], ["adjustment", "Adj."], ["variance", "Variance"], ["variancePct", "Var %"],
  ["status", "Status"], ["workStatus", "Follow-up"],
];

function Pager({ page, pageSize, total, onPage }) {
  const pages = Math.max(1, Math.ceil(total / pageSize));
  return (
    <div className="flex items-center gap-2 text-xs text-slate-500">
      <span>{total} line{total === 1 ? "" : "s"}</span>
      <button className={plain} disabled={page <= 1} onClick={() => onPage(page - 1)} aria-label="Previous page"><ChevronLeft size={14} /></button>
      <span>Page {page} of {pages}</span>
      <button className={plain} disabled={page >= pages} onClick={() => onPage(page + 1)} aria-label="Next page"><ChevronRight size={14} /></button>
    </div>
  );
}

function TotalsStrip({ t }) {
  if (!t) return null;
  return (
    <div className="grid grid-cols-3 md:grid-cols-9 gap-2 text-xs mb-3">
      {[["Lines", t.lines], ["Billed", cents(t.billedCents)], ["Expected", cents(t.expectedCents)], ["Allowed", cents(t.allowedCents)],
        ["Paid", cents(t.paidCents)], ["Patient resp", cents(t.patientRespCents)], ["Underpayment", cents(t.underpaymentCents)],
        ["Overpayment", cents(t.overpaymentCents)], ["Open to recover", cents(t.openUnderpaymentCents)]].map(([l, v]) => (
        <div key={l} className="bg-white border border-slate-200 rounded-lg px-2 py-1.5"><div className="text-slate-400">{l}</div><div className="font-semibold text-slate-800">{v}</div></div>
      ))}
    </div>
  );
}

function Report({ filters, setFilters, insurers, onOpen, isAdmin, reloadKey }) {
  const [sort, setSort] = useState({ key: "dos", dir: "desc" });
  const [page, setPage] = useState(1);
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [recalc, setRecalc] = useState(false);
  const [tick, setTick] = useState(0);
  // A new filter or sort starts again at page 1.
  const changeFilters = (f) => { setPage(1); setFilters(f); };
  const fkey = toQuery(filters);
  useEffect(() => {
    let alive = true;
    api(`/api/contract-variance/report?${toQuery(Object.fromEntries(new URLSearchParams(fkey)), { sort: sort.key, dir: sort.dir, page, pageSize: 50 })}`)
      .then((d) => { if (alive) { setData(d); setError(""); } })
      .catch((e) => { if (alive) setError(e?.message || "Could not load."); });
    return () => { alive = false; };
  }, [fkey, sort, page, reloadKey, tick]);
  const head = (key, label) => (
    <th key={label} className={`px-2 py-2 font-medium whitespace-nowrap ${["billed", "expected", "allowed", "paid", "patientResp", "adjustment", "variance", "variancePct"].includes(key) ? "text-right" : ""}`}>
      {key ? <button className="hover:text-slate-800" onClick={() => { setPage(1); setSort((s) => ({ key, dir: s.key === key && s.dir === "desc" ? "asc" : "desc" })); }}>
        {label}{sort.key === key ? (sort.dir === "desc" ? " ▼" : " ▲") : ""}</button> : label}
    </th>
  );
  return (
    <div>
      <Filters key={fkey} filters={filters} setFilters={changeFilters} insurers={insurers} />
      <div className="flex flex-wrap items-center justify-between gap-2 mb-2">
        <p className="text-xs text-slate-500">{data?.filters?.join(" · ")}</p>
        <div className="flex items-center gap-2">
          {isAdmin && <button className={plain} onClick={() => setRecalc(true)}><RefreshCw size={13} className="inline mr-1" />Recalculate…</button>}
          <ExportButtons kind="report" filters={filters} extra={{ sort: sort.key, dir: sort.dir }} />
        </div>
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      <TotalsStrip t={data?.totals} />
      <div className="bg-white border border-slate-200 rounded-xl overflow-x-auto">
        <table className="w-full text-xs">
          <thead><tr className="text-left text-slate-500 border-b border-slate-200 bg-slate-50">{REPORT_COLUMNS.map(([k, l]) => head(k, l))}</tr></thead>
          <tbody>
            {(data?.rows || []).map((r) => (
              <tr key={r.id} onClick={() => onOpen(r.id)} className={`border-b border-slate-100 cursor-pointer hover:bg-slate-50 ${r.status === "UNDERPAID" ? "border-l-4 border-l-rose-400" : r.status === "OVERPAID" ? "border-l-4 border-l-violet-400" : ""}`}>
                <td className="px-2 py-1.5 whitespace-nowrap">{r.paymentDate}</td>
                <td className="px-2 whitespace-nowrap">{r.dos}</td>
                <td className="px-2">{r.patientName || r.patientId}{r.isDemo && <span className="ml-1 text-[10px] text-amber-700">DEMO</span>}</td>
                <td className="px-2 whitespace-nowrap">{r.claimId || r.chargeId}</td>
                <td className="px-2">{r.payerName}{r.planName ? <span className="text-slate-400"> · {r.planName}</span> : ""}</td>
                <td className="px-2">{r.provider}</td>
                <td className="px-2 whitespace-nowrap">{r.cpt}{r.modifier ? `-${r.modifier}` : ""}</td>
                <td className="px-2">{units(r.unitsX100)}</td>
                <td className="px-2 text-right">{cents(r.billedCents)}</td>
                <td className="px-2 text-right">{cents(r.expectedCents)}</td>
                <td className="px-2 text-right">{cents(r.allowedCents)}</td>
                <td className="px-2 text-right">{cents(r.paidCents)}</td>
                <td className="px-2 text-right">{cents(r.patientRespCents)}</td>
                <td className="px-2 text-right">{cents(r.adjustmentCents)}</td>
                <td className={`px-2 text-right font-medium ${r.status === "UNDERPAID" ? "text-rose-700" : r.status === "OVERPAID" ? "text-violet-700" : ""}`}>{cents(r.varianceCents)}</td>
                <td className="px-2 text-right">{pct(r.varianceBp)}</td>
                <td className="px-2"><VarianceBadge row={r} size="xs" /></td>
                <td className="px-2 whitespace-nowrap">{r.workStatus ? WORK_LABEL[r.workStatus] : ""}</td>
              </tr>
            ))}
            {data && !data.rows.length && <tr><td colSpan={REPORT_COLUMNS.length} className="px-3 py-6 text-center text-slate-400">No payment checks match these filters.</td></tr>}
          </tbody>
        </table>
      </div>
      {data && <div className="mt-2 flex justify-end"><Pager page={data.page} pageSize={data.pageSize} total={data.total} onPage={setPage} /></div>}
      {data?.subtotals?.length > 0 && (
        <div className="bg-white border border-slate-200 rounded-xl mt-4 overflow-x-auto">
          <div className="px-3 py-2 text-sm font-medium text-slate-700">Subtotals by payer and plan</div>
          <table className="w-full text-xs">
            <thead><tr className="text-left text-slate-500 border-y border-slate-200 bg-slate-50"><th className="px-2 py-1.5">Payer</th><th className="px-2">Plan</th><th className="px-2 text-right">Lines</th><th className="px-2 text-right">Expected</th><th className="px-2 text-right">Allowed</th><th className="px-2 text-right">Paid</th><th className="px-2 text-right">Underpaid</th><th className="px-2 text-right">Overpaid</th><th className="px-2 text-right">Correct</th></tr></thead>
            <tbody>
              {data.subtotals.map((g) => (
                <tr key={g.key} className="border-b border-slate-100 hover:bg-slate-50 cursor-pointer" onClick={() => changeFilters({ ...filters, ...g.drill })}>
                  <td className="px-2 py-1.5">{g.label}</td><td className="px-2">{g.sub}</td><td className="px-2 text-right">{g.totals.lines}</td>
                  <td className="px-2 text-right">{cents(g.totals.expectedCents)}</td><td className="px-2 text-right">{cents(g.totals.allowedCents)}</td><td className="px-2 text-right">{cents(g.totals.paidCents)}</td>
                  <td className="px-2 text-right text-rose-700">{cents(g.totals.underpaymentCents)}</td><td className="px-2 text-right text-violet-700">{cents(g.totals.overpaymentCents)}</td><td className="px-2 text-right">{pct(g.totals.correctPercentBp)}</td>
                </tr>
              ))}
              <tr className="font-semibold bg-slate-50"><td className="px-2 py-1.5">Grand total</td><td></td><td className="px-2 text-right">{data.totals.lines}</td>
                <td className="px-2 text-right">{cents(data.totals.expectedCents)}</td><td className="px-2 text-right">{cents(data.totals.allowedCents)}</td><td className="px-2 text-right">{cents(data.totals.paidCents)}</td>
                <td className="px-2 text-right text-rose-700">{cents(data.totals.underpaymentCents)}</td><td className="px-2 text-right text-violet-700">{cents(data.totals.overpaymentCents)}</td><td className="px-2 text-right">{pct(data.totals.correctPercentBp)}</td></tr>
            </tbody>
          </table>
        </div>
      )}
      {recalc && <RecalcDialog filters={filters} onClose={(changed) => { setRecalc(false); if (changed) setTick((n) => n + 1); }} />}
    </div>
  );
}

function RecalcDialog({ filters, onClose }) {
  const [reason, setReason] = useState("");
  const [includeMissing, setIncludeMissing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState(null);
  const [error, setError] = useState("");
  async function run() {
    setBusy(true); setError("");
    try {
      const f = Object.fromEntries(Object.entries(filters).filter(([, v]) => v !== ""));
      setResult(await api("/api/contract-variance/recalculate", { method: "POST", body: { filters: f, includeMissing, reason } }));
    } catch (e) { setError(e?.message || "Recalculation failed."); }
    setBusy(false);
  }
  return (
    <div className="fixed inset-0 bg-slate-900/40 flex items-center justify-center z-50 p-4">
      <div className="bg-white rounded-xl shadow-xl w-full max-w-lg p-5">
        <h3 className="font-semibold text-slate-800 mb-2">Recalculate variance</h3>
        <p className="text-xs text-slate-500 mb-3">
          Recalculates every line matching the current filters with today's contracted rates and tolerance. Payments, balances and follow-up
          work are not changed; each changed line records what it was before. Snapshots otherwise never change when rates change.
        </p>
        <label className="block mb-2"><Label>Reason (required, kept in the history)</Label>
          <input className={input} value={reason} onChange={(e) => setReason(e.target.value)} placeholder="e.g. 2026 Acme fee schedule corrected" /></label>
        <label className="flex items-start gap-2 text-xs text-slate-600 mb-3">
          <input type="checkbox" checked={includeMissing} onChange={(e) => setIncludeMissing(e.target.checked)} className="mt-0.5 accent-teal-600" />
          <span>Also check insurance payments posted before the contract check existed. Needs a date-of-service From and To in the filters.</span>
        </label>
        {error && <Notice tone="error">{error}</Notice>}
        {result && <Notice tone="ok">{result.checked} lines checked, {result.changed} changed{result.backfilled ? `, ${result.backfilled} earlier payments checked` : ""}.{result.backfillErrors?.length ? ` ${result.backfillErrors.length} could not be checked.` : ""}</Notice>}
        <div className="flex justify-end gap-2 mt-3">
          <button className={plain} onClick={() => onClose(Boolean(result))}>{result ? "Close" : "Cancel"}</button>
          {!result && <button className={primary} disabled={busy || !reason.trim()} onClick={run}>{busy ? "Recalculating…" : "Recalculate"}</button>}
        </div>
      </div>
    </div>
  );
}

// ---------- workqueue ----------

function Workqueue({ filters, setFilters, insurers, onOpen, canWork, reloadKey }) {
  const [tab, setTab] = useState("open");
  const [assigned, setAssigned] = useState("");
  const [page, setPage] = useState(1);
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [sel, setSel] = useState({});
  const [users, setUsers] = useState([]);
  const [bulk, setBulk] = useState({ workStatus: "", assignedTo: "", followUp: "", note: "" });
  const [msg, setMsg] = useState(null);
  const [tick, setTick] = useState(0);
  const statusFilter = tab === "all" ? "" : tab.toUpperCase();
  const query = { ...filters, status: statusFilter || filters.status, assignedTo: assigned };
  const queryKey = JSON.stringify(query);
  // A different slice of the queue starts at page 1 with nothing selected.
  const restart = () => { setPage(1); setSel({}); };
  const changeFilters = (f) => { restart(); setFilters(f); };
  useEffect(() => {
    let alive = true;
    api(`/api/contract-variance/workqueue?${toQuery(JSON.parse(queryKey), { page, pageSize: 50 })}`)
      .then((d) => { if (alive) { setData(d); setError(""); } })
      .catch((e) => { if (alive) setError(e?.message || "Could not load."); });
    return () => { alive = false; };
  }, [queryKey, page, reloadKey, tick]);
  useEffect(() => { api("/api/contract-variance/assignees").then((r) => setUsers(r.users || [])).catch(() => {}); }, []);
  const ids = Object.keys(sel).filter((k) => sel[k]);
  async function applyBulk() {
    setMsg(null);
    const body = { ids };
    if (bulk.workStatus) body.workStatus = bulk.workStatus;
    if (bulk.assignedTo) body.assignedTo = bulk.assignedTo === "none" ? "" : bulk.assignedTo;
    if (bulk.followUp) body.followUp = bulk.followUp;
    if (bulk.note) body.note = bulk.note;
    try {
      const r = await api("/api/contract-variance/bulk", { method: "POST", body });
      setMsg({ ok: true, text: `${r.updated} line${r.updated === 1 ? "" : "s"} updated.` });
      setSel({}); setBulk({ workStatus: "", assignedTo: "", followUp: "", note: "" }); setTick((n) => n + 1);
    } catch (e) { setMsg({ ok: false, text: e?.message || "Nothing was changed." }); }
  }
  const counts = data?.counts || {};
  return (
    <div>
      <Filters key={toQuery(filters)} filters={filters} setFilters={changeFilters} insurers={insurers} showStatus={false} compact />
      <div className="flex flex-wrap items-center justify-between gap-2 mb-2">
        <div className="flex flex-wrap gap-1">
          {[["open", "Open"], ["appealed", "Appealed"], ["recovered", "Recovered"], ["corrected", "Corrected"], ["written_off", "Written off"], ["ignored", "Ignored"], ["all", "All"]].map(([k, l]) => (
            <button key={k} onClick={() => { restart(); setTab(k); }} className={`px-2.5 py-1 text-xs rounded-md border ${tab === k ? "bg-slate-900 text-white border-slate-900" : "bg-white text-slate-600 border-slate-200 hover:bg-slate-50"}`}>
              {l}{k !== "all" && counts[k] ? ` (${counts[k]})` : ""}
            </button>
          ))}
          <select className="ml-2 border border-slate-200 rounded-md text-xs px-2" value={assigned} onChange={(e) => { restart(); setAssigned(e.target.value); }}>
            <option value="">Anyone</option><option value="none">Unassigned</option>
            {users.map((u) => <option key={u.id} value={u.id}>{u.name}</option>)}
          </select>
        </div>
        <ExportButtons kind="workqueue" filters={query} />
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      {canWork && ids.length > 0 && (
        <div className="flex flex-wrap items-end gap-2 bg-teal-50 border border-teal-200 rounded-lg p-2 mb-2 text-xs">
          <span className="font-medium text-teal-800 self-center">{ids.length} selected</span>
          <label><Label>Status</Label><select className={input} value={bulk.workStatus} onChange={(e) => setBulk({ ...bulk, workStatus: e.target.value })}><option value="">No change</option>{WORK_STATUSES.map(([k, l]) => <option key={k} value={k}>{l}</option>)}</select></label>
          <label><Label>Assign</Label><select className={input} value={bulk.assignedTo} onChange={(e) => setBulk({ ...bulk, assignedTo: e.target.value })}><option value="">No change</option><option value="none">Unassign</option>{users.map((u) => <option key={u.id} value={u.id}>{u.name}</option>)}</select></label>
          <label><Label>Follow-up date</Label><input type="date" className={input} value={bulk.followUp} onChange={(e) => setBulk({ ...bulk, followUp: e.target.value })} /></label>
          <label className="flex-1 min-w-[180px]"><Label>Note / reason</Label><input className={input} value={bulk.note} onChange={(e) => setBulk({ ...bulk, note: e.target.value })} /></label>
          <button className={primary} onClick={applyBulk}>Apply</button>
        </div>
      )}
      {msg && <div className="mb-2"><Notice tone={msg.ok ? "ok" : "error"}>{msg.text}</Notice></div>}
      <TotalsStrip t={data?.totals} />
      <div className="bg-white border border-slate-200 rounded-xl overflow-x-auto">
        <table className="w-full text-xs">
          <thead><tr className="text-left text-slate-500 border-b border-slate-200 bg-slate-50">
            {canWork && <th className="px-2 py-2"><input type="checkbox" aria-label="Select all" checked={!!data?.rows?.length && data.rows.every((r) => sel[r.id])} onChange={(e) => setSel(Object.fromEntries((data?.rows || []).map((r) => [r.id, e.target.checked])))} /></th>}
            <th className="px-2 py-2">Follow-up</th><th className="px-2">Due</th><th className="px-2">Assigned</th><th className="px-2">Patient</th><th className="px-2">DOS</th><th className="px-2">Claim #</th>
            <th className="px-2">Payer / plan</th><th className="px-2">CPT</th><th className="px-2 text-right">Expected</th><th className="px-2 text-right">Allowed</th><th className="px-2 text-right">Variance</th><th className="px-2">Status</th><th className="px-2 text-right">Recovered</th><th className="px-2">Appeal</th>
          </tr></thead>
          <tbody>
            {(data?.rows || []).map((r) => {
              const overdue = r.followUp && r.followUp <= new Date().toISOString().slice(0, 10) && (r.workStatus === "open" || r.workStatus === "appealed");
              return (
                <tr key={r.id} className="border-b border-slate-100 hover:bg-slate-50 cursor-pointer" onClick={() => onOpen(r.id)}>
                  {canWork && <td className="px-2" onClick={(e) => e.stopPropagation()}><input type="checkbox" aria-label="Select line" checked={!!sel[r.id]} onChange={(e) => setSel({ ...sel, [r.id]: e.target.checked })} /></td>}
                  <td className="px-2 py-1.5 whitespace-nowrap">{WORK_LABEL[r.workStatus]}</td>
                  <td className={`px-2 whitespace-nowrap ${overdue ? "text-rose-700 font-medium" : ""}`}>{r.followUp || "—"}</td>
                  <td className="px-2">{r.assignedName || "—"}</td>
                  <td className="px-2">{r.patientName || r.patientId}</td>
                  <td className="px-2 whitespace-nowrap">{r.dos}</td>
                  <td className="px-2">{r.claimId || r.chargeId}</td>
                  <td className="px-2">{r.payerName}{r.planName ? <span className="text-slate-400"> · {r.planName}</span> : ""}</td>
                  <td className="px-2">{r.cpt}</td>
                  <td className="px-2 text-right">{cents(r.expectedCents)}</td>
                  <td className="px-2 text-right">{cents(r.allowedCents)}</td>
                  <td className={`px-2 text-right font-medium ${r.status === "UNDERPAID" ? "text-rose-700" : r.status === "OVERPAID" ? "text-violet-700" : ""}`}>{cents(r.varianceCents)}</td>
                  <td className="px-2"><VarianceBadge row={r} size="xs" /></td>
                  <td className="px-2 text-right">{r.recoveredCents ? cents(r.recoveredCents) : ""}</td>
                  <td className="px-2">{r.appealRef}</td>
                </tr>
              );
            })}
            {data && !data.rows.length && <tr><td colSpan={15} className="px-3 py-6 text-center text-slate-400">Nothing in this part of the workqueue.</td></tr>}
          </tbody>
        </table>
      </div>
      {data && <div className="mt-2 flex justify-end"><Pager page={data.page} pageSize={data.pageSize} total={data.total} onPage={setPage} /></div>}
    </div>
  );
}

// ---------- area ----------

/** Reports → Contract Performance / Variance report / Workqueue. */
export function ContractVarianceArea({ insurers, onOpenPatient, canWork, isAdmin }) {
  const [filters, setFilters] = useState(EMPTY_FILTERS);
  const [tab, setTab] = useState("dashboard");
  const [openId, setOpenId] = useState(null);
  const [reloadKey, setReloadKey] = useState(0);
  const activeInsurers = useMemo(() => (insurers || []).filter((i) => i && i.id).sort((a, b) => String(a.name).localeCompare(String(b.name))), [insurers]);
  return (
    <div>
      <div className="flex gap-1 mb-3">
        {[["dashboard", "Contract performance"], ["report", "Contract variance report"], ["workqueue", "Underpayment / overpayment workqueue"]].map(([k, l]) => (
          <button key={k} onClick={() => setTab(k)} className={`px-3 py-1.5 text-sm rounded-md border ${tab === k ? "bg-teal-600 text-white border-teal-600" : "bg-white text-slate-600 border-slate-200 hover:bg-slate-50"}`}>{l}</button>
        ))}
      </div>
      {tab === "dashboard" && <Dashboard filters={filters} setFilters={setFilters} insurers={activeInsurers} onDrill={(f) => { setFilters({ ...EMPTY_FILTERS, ...f }); setTab("report"); }} />}
      {tab === "report" && <Report filters={filters} setFilters={setFilters} insurers={activeInsurers} onOpen={setOpenId} isAdmin={isAdmin} reloadKey={reloadKey} />}
      {tab === "workqueue" && <Workqueue filters={filters} setFilters={setFilters} insurers={activeInsurers} onOpen={setOpenId} canWork={canWork} reloadKey={reloadKey} />}
      {openId && (
        <VarianceDetail id={openId} canWork={canWork}
          onOpenPatient={onOpenPatient ? (pid) => { setOpenId(null); onOpenPatient(pid); } : undefined}
          onChanged={() => setReloadKey((n) => n + 1)}
          onClose={(next) => setOpenId(next || null)} />
      )}
      <p className="text-[11px] text-slate-400 mt-4 flex items-center gap-1"><AlertTriangle size={11} /> The contract check is informational. It never changes balances, batch totals or claim status.</p>
    </div>
  );
}
