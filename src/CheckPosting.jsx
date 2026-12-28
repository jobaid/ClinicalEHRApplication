// Billing > Post payments > Manual post > Check / EOB postings.
//
// One insurance check (or EFT / paper EOB) entered once as a header and posted across as many
// patients as it pays. The header is saved as soon as it is created, so a posting can be left and
// resumed. Every total, the remaining amount and the status come from the server
// (server/manual_posting.go); this screen only formats them. The ledger entries a line writes are
// the same ones a manual payment always wrote, so the patient ledger, batches and reports see
// them as before, now with the payer, plan and check number on each.

import { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle, ArrowLeft, CheckCircle2, Download, Eye, FileSpreadsheet, History, Loader2, Lock, Pencil, Plus,
  Printer, RefreshCw, RotateCcw, Search, Undo2, X,
} from "lucide-react";
import { api, apiBlob } from "./firebase/apiClient";
import { usePlans, STATUS_META } from "./contractVarianceUtils";
import { payerPlan } from "./checkPostingUtils";

// ---------- formatting ----------

const input = "w-full border border-slate-300 rounded-lg px-2.5 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-teal-500 focus:border-teal-500 disabled:bg-slate-50";
const primary = "text-sm rounded-lg px-3.5 py-2 bg-teal-600 text-white font-medium hover:bg-teal-700 disabled:opacity-50";
const plain = "text-sm rounded-lg px-3 py-1.5 border border-slate-200 text-slate-700 bg-white hover:bg-slate-50 disabled:opacity-50";
const danger = "text-sm rounded-lg px-3 py-1.5 border border-rose-200 text-rose-700 bg-rose-50 hover:bg-rose-100 disabled:opacity-50";

const usd = (c) => (c === null || c === undefined ? "—" : (c / 100).toLocaleString("en-US", { style: "currency", currency: "USD" }));
const fmtDate = (d) => {
  if (!d) return "—";
  const m = /^(\d{4})-(\d{2})-(\d{2})/.exec(d);
  return m ? `${m[2]}/${m[3]}/${m[1]}` : d;
};
const fmtWhen = (t) => (t ? new Date(t).toLocaleString("en-US", { month: "2-digit", day: "2-digit", year: "numeric", hour: "numeric", minute: "2-digit" }) : "—");
const today = () => {
  const d = new Date();
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
};
/** Browser-side cents, for the live hints only. The server parses every amount itself. */
const toCents = (v) => {
  const s = String(v ?? "").replace(/[$,\s]/g, "");
  if (s === "") return 0;
  const n = Number(s);
  return Number.isFinite(n) ? Math.round(n * 100) : NaN;
};
const centsInput = (c) => (c === null || c === undefined ? "" : (c / 100).toFixed(2));
const balanceCents = (c) => Math.round(((c.charge || 0) - (c.paid || 0) - (c.writeoff || 0) - (c.credits || 0)) * 100);

const METHODS = [["check", "Check"], ["eft", "EFT"], ["era", "ERA"], ["other", "Other"]];
const METHOD_LABEL = Object.fromEntries(METHODS);
const STATUS = {
  open: { label: "Open", cls: "bg-sky-50 text-sky-700 border-sky-200" },
  balanced: { label: "Balanced", cls: "bg-emerald-50 text-emerald-700 border-emerald-200" },
  overposted: { label: "Overposted", cls: "bg-rose-50 text-rose-700 border-rose-300" },
  closed: { label: "Closed", cls: "bg-slate-100 text-slate-600 border-slate-300" },
};
const EVENT_LABEL = {
  created: "Posting created", "payment posted": "Payment posted", "total edited": "Check total edited",
  "check number edited": "Check number edited", "check date edited": "Check date edited", "posting date edited": "Posting date edited",
  "header edited": "Check details edited", "plan changed": "Plan changed", "line edited": "Line edited", "line reversed": "Line reversed",
  closed: "Closed", "closed with unapplied amount": "Closed with unapplied amount", reopened: "Reopened", "duplicate override": "Duplicate check overridden",
};

function StatusBadge({ status }) {
  const s = STATUS[status] || STATUS.open;
  return <span className={`inline-flex items-center rounded-full border px-2 py-0.5 text-xs font-medium ${s.cls}`}>{s.label}</span>;
}

function Dialog({ title, onClose, children, wide }) {
  return (
    <div className="fixed inset-0 bg-slate-900/40 flex items-center justify-center z-50 p-4 print:hidden" role="dialog" aria-label={title}>
      <div className={`bg-white rounded-xl shadow-xl w-full ${wide ? "max-w-3xl" : "max-w-lg"} max-h-[88vh] overflow-y-auto`}>
        <div className="flex items-center justify-between px-5 py-3.5 border-b border-slate-200 sticky top-0 bg-white">
          <h3 className="font-semibold text-slate-800">{title}</h3>
          <button onClick={onClose} className="text-slate-400 hover:text-slate-600" aria-label="Close"><X size={18} /></button>
        </div>
        <div className="p-5">{children}</div>
      </div>
    </div>
  );
}

function L({ label, children, hint, className = "" }) {
  return (
    <label className={`block ${className}`}>
      <span className="block text-xs font-medium text-slate-500 mb-1">{label}</span>
      {children}
      {hint && <span className="block text-[11px] text-slate-400 mt-0.5">{hint}</span>}
    </label>
  );
}

function ErrorText({ children }) {
  if (!children) return null;
  return <p className="text-sm text-rose-700 bg-rose-50 border border-rose-200 rounded-lg px-3 py-2 mt-3">{children}</p>;
}

async function download(path) {
  const { blob, filename } = await apiBlob(path, { method: "GET" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url; a.download = filename; document.body.appendChild(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}

const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

/** The printed posting report: the same figures as the screen, from the same server response. */
function printReport(d) {
  const p = d.posting;
  const rows = d.lines.map((l) => `<tr class="${l.status === "reversed" ? "rev" : ""}"><td>${esc(l.patientName)}<br><small>${esc(l.patientId)}</small></td>
    <td>${esc(fmtDate(l.dos))}</td><td>${esc(l.claimId)}</td><td>${esc(l.cpt)}</td><td>${esc(payerPlan(l.payerName, l.planName))}</td>
    <td class="n">${usd(l.allowedCents)}</td><td class="n">${usd(l.paidCents)}</td><td class="n">${usd(l.deductibleCents + l.copayCents + l.coinsuranceCents)}</td>
    <td class="n">${usd(l.contractualCents + l.otherAdjCents)}</td><td>${esc([l.denialCodes, l.remarkCodes].filter(Boolean).join(" / "))}</td>
    <td>${l.status === "reversed" ? "Reversed" : "Posted"}</td><td>${esc(l.postedByName)}</td></tr>`).join("");
  const subs = d.subtotals.map((s) => `<tr><td>${esc(payerPlan(s.payerName, s.planName))}</td><td class="n">${s.lines}</td><td class="n">${usd(s.paidCents)}</td></tr>`).join("");
  const audit = [...d.audit].reverse().map((a) => `<tr><td>${esc(fmtWhen(a.at))}</td><td>${esc(a.actorName)}</td><td>${esc(EVENT_LABEL[a.event] || a.event)}</td>
    <td>${esc(a.patientName)}</td><td class="n">${a.amountCents == null ? "" : usd(a.amountCents)}</td><td>${esc(a.reason)}</td></tr>`).join("");
  const html = `<!doctype html><html><head><meta charset="utf-8"><title>${esc(p.ref)} posting report</title><style>
    body{font:12px system-ui,sans-serif;color:#0f172a;margin:24px} h1{font-size:18px;margin:0 0 4px} h2{font-size:14px;margin:18px 0 6px}
    table{border-collapse:collapse;width:100%} th,td{border-bottom:1px solid #e2e8f0;padding:4px 6px;text-align:left;vertical-align:top}
    th{background:#f1f5f9;font-weight:600} .n{text-align:right;white-space:nowrap} .rev td{color:#94a3b8;text-decoration:line-through}
    .grid{display:grid;grid-template-columns:repeat(4,1fr);gap:6px 18px;margin:10px 0} .grid div span{display:block;color:#64748b;font-size:11px}
    tfoot td{font-weight:700} small{color:#64748b} @media print{body{margin:0}}</style></head><body>
    <h1>Manual posting report — ${esc(p.ref)}</h1><div>${esc(p.payerName)} · ${esc(METHOD_LABEL[p.method] || p.method)} #${esc(p.checkNumber)}</div>
    <div class="grid">
      <div><span>Check date</span>${esc(fmtDate(p.checkDate))}</div><div><span>Posting date</span>${esc(fmtDate(p.postingDate))}</div>
      <div><span>EOB reference</span>${esc(p.eobReference || "—")}</div><div><span>Status</span>${esc(STATUS[p.displayStatus]?.label || p.displayStatus)}</div>
      <div><span>Check total</span>${usd(p.totalCents)}</div><div><span>Posted</span>${usd(p.postedCents)}</div>
      <div><span>Remaining</span>${usd(p.remainingCents)}</div><div><span>Lines</span>${p.lineCount}</div>
    </div>
    ${p.status === "closed" && p.unappliedCents ? `<p>Closed with ${usd(p.unappliedCents)} unapplied: ${esc(p.unappliedReason)}</p>` : ""}
    <h2>Lines</h2><table><thead><tr><th>Patient</th><th>DOS</th><th>Claim</th><th>CPT</th><th>Payer — plan</th><th class="n">Allowed</th><th class="n">Paid</th>
      <th class="n">Patient resp.</th><th class="n">Adjustments</th><th>Codes</th><th>Status</th><th>Posted by</th></tr></thead><tbody>${rows}</tbody></table>
    <h2>Subtotals by plan</h2><table><thead><tr><th>Payer — plan</th><th class="n">Lines</th><th class="n">Paid</th></tr></thead><tbody>${subs}</tbody>
      <tfoot><tr><td>Grand total</td><td class="n">${d.totals.lines}</td><td class="n">${usd(d.totals.paidCents)}</td></tr></tfoot></table>
    <h2>Edit and audit history</h2><table><thead><tr><th>When</th><th>User</th><th>Event</th><th>Patient</th><th class="n">Amount</th><th>Reason</th></tr></thead><tbody>${audit}</tbody></table>
    <script>window.onload=function(){window.print()}</script></body></html>`;
  const w = window.open("", "_blank");
  if (!w) { alert("Allow pop-ups for this site to print the report."); return; }
  w.document.open(); w.document.write(html); w.document.close();
}

// ---------- the area ----------

/**
 * @param {object} props
 * @param {string} [props.openPostingId] open this posting straight away (from a ledger link)
 * @param {(patientId: string) => void} [props.onOpenLedger] go to a patient's ledger
 */
export default function CheckPostingArea({ charges, claims, policies, insurances, session, hasOpenBatch, openPostingId, onOpenLedger }) {
  const [openId, setOpenId] = useState(openPostingId || null);
  const [tab, setTab] = useState("postings");
  const [adding, setAdding] = useState(false);
  const isManager = session?.role === "SUPER_ADMIN" || session?.role === "MANAGER";

  if (openId) {
    return (
      <PostingView id={openId} onBack={() => setOpenId(null)} charges={charges} claims={claims} policies={policies}
        insurances={insurances} isManager={isManager} hasOpenBatch={hasOpenBatch} onOpenLedger={onOpenLedger} onOpenPosting={setOpenId} />
    );
  }
  return (
    <div>
      <div className="flex items-center justify-between mb-3">
        <div className="flex items-center gap-1 border border-slate-200 bg-white rounded-lg p-1">
          {[["postings", "Check / EOB postings"], ["audit", "Audit trail"]].map(([k, l]) => (
            <button key={k} onClick={() => setTab(k)} className={`px-3 py-1.5 text-sm rounded-md ${tab === k ? "bg-slate-900 text-white" : "text-slate-500 hover:bg-slate-50"}`}>{l}</button>
          ))}
        </div>
        <button className={primary} onClick={() => setAdding(true)}><Plus size={15} className="inline -mt-0.5 mr-1" />Add Posting</button>
      </div>
      {tab === "postings" ? <PostingList onOpen={setOpenId} insurances={insurances} /> : <AuditSearch onOpenPosting={setOpenId} />}
      {adding && (
        <HeaderDialog mode="create" insurances={insurances} isManager={isManager} onClose={() => setAdding(false)}
          onSaved={(d) => { setAdding(false); setOpenId(d.posting.id); }} onOpenExisting={(id) => { setAdding(false); setOpenId(id); }} />
      )}
    </div>
  );
}

// ---------- list ----------

function useDebounced(value, ms = 250) {
  const [v, setV] = useState(value);
  useEffect(() => {
    const t = setTimeout(() => setV(value), ms);
    return () => clearTimeout(t);
  }, [value, ms]);
  return v;
}

function PostingList({ onOpen, insurances }) {
  const [f, setF] = useState({ q: "", status: "open", remaining: "", payerId: "", from: "", to: "" });
  const [rev, setRev] = useState(0);
  const query = useDebounced(new URLSearchParams(Object.entries(f).filter(([, v]) => v)).toString());
  const key = `${query}#${rev}`;
  const [res, setRes] = useState({ key: "", rows: [], error: "" });
  useEffect(() => {
    let alive = true;
    api(`/api/check-postings?${query}`)
      .then((r) => { if (alive) setRes({ key, rows: r.postings || [], error: "" }); })
      .catch((e) => { if (alive) setRes({ key, rows: [], error: e?.message || "Could not load postings." }); });
    return () => { alive = false; };
  }, [query, key]);
  const set = (k) => (e) => setF((x) => ({ ...x, [k]: e.target.value }));
  const loading = res.key !== key;
  return (
    <div className="bg-white border border-slate-200 rounded-xl">
      <div className="p-3 grid grid-cols-6 gap-2 border-b border-slate-100 items-end">
        <L label="Search" className="col-span-2">
          <div className="relative">
            <Search size={14} className="absolute left-2.5 top-2.5 text-slate-400" />
            <input className={`${input} pl-8`} value={f.q} onChange={set("q")} placeholder="Check #, payer, EOB ref or MP- number" aria-label="Search postings" />
          </div>
        </L>
        <L label="Status">
          <select className={input} value={f.status} onChange={set("status")} aria-label="Status">
            <option value="">All</option><option value="open">Open (any)</option><option value="unapplied">Open, money left</option>
            <option value="balanced">Balanced</option><option value="overposted">Overposted</option><option value="closed">Closed</option>
          </select>
        </L>
        <L label="Payer">
          <select className={input} value={f.payerId} onChange={set("payerId")} aria-label="Payer">
            <option value="">All payers</option>
            {insurances.map((i) => <option key={i.id} value={i.id}>{i.name}</option>)}
          </select>
        </L>
        <L label="Posted from"><input type="date" className={input} value={f.from} onChange={set("from")} /></L>
        <L label="to"><input type="date" className={input} value={f.to} onChange={set("to")} /></L>
      </div>
      <div className="px-3 py-2 flex items-center gap-3 text-xs text-slate-500 border-b border-slate-100">
        <label className="flex items-center gap-1.5">Remaining
          <select className="border border-slate-300 rounded px-1.5 py-0.5" value={f.remaining} onChange={set("remaining")} aria-label="Remaining">
            <option value="">any</option><option value="nonzero">not zero</option><option value="zero">zero</option>
          </select>
        </label>
        <button className="ml-auto text-slate-500 hover:text-slate-800" onClick={() => setRev((n) => n + 1)}><RefreshCw size={13} className={`inline mr-1 ${loading ? "animate-spin" : ""}`} />Refresh</button>
      </div>
      <table className="w-full text-sm">
        <thead>
          <tr className="text-left text-xs text-slate-500 border-b border-slate-200">
            {["Posting", "Payer", "Check #", "Check date", "Posted on", "Total", "Posted", "Remaining", "Lines", "Status", ""].map((h, i) => (
              <th key={i} className={`px-3 py-2 font-medium ${["Total", "Posted", "Remaining", "Lines"].includes(h) ? "text-right" : ""}`}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {res.rows.map((p) => (
            <tr key={p.id} className="border-b border-slate-100 last:border-0 hover:bg-slate-50 cursor-pointer" onClick={() => onOpen(p.id)}>
              <td className="px-3 py-2 font-mono text-xs text-slate-600">{p.ref}</td>
              <td className="px-3 py-2">{p.payerName}{p.defaultPlan && <span className="text-slate-400 text-xs block">{p.defaultPlan}</span>}</td>
              <td className="px-3 py-2 font-medium">{p.checkNumber}<span className="text-slate-400 text-xs ml-1">{METHOD_LABEL[p.method]}</span></td>
              <td className="px-3 py-2 text-slate-600">{fmtDate(p.checkDate)}</td>
              <td className="px-3 py-2 text-slate-600">{fmtDate(p.postingDate)}</td>
              <td className="px-3 py-2 text-right">{usd(p.totalCents)}</td>
              <td className="px-3 py-2 text-right text-emerald-700">{usd(p.postedCents)}</td>
              <td className={`px-3 py-2 text-right font-medium ${p.remainingCents < 0 ? "text-rose-600" : p.remainingCents > 0 ? "text-amber-700" : "text-slate-700"}`}>{usd(p.remainingCents)}</td>
              <td className="px-3 py-2 text-right">{p.lineCount}</td>
              <td className="px-3 py-2"><StatusBadge status={p.displayStatus} /></td>
              <td className="px-3 py-2 text-right"><span className="text-xs text-teal-700">{p.status === "closed" ? "View" : "Resume"} →</span></td>
            </tr>
          ))}
          {!loading && res.rows.length === 0 && !res.error && <tr><td colSpan={11} className="px-3 py-8 text-center text-slate-400">No postings match. Use Add Posting to enter a check.</td></tr>}
          {res.error && <tr><td colSpan={11} className="px-3 py-4 text-center text-rose-700">{res.error}</td></tr>}
          {loading && res.rows.length === 0 && <tr><td colSpan={11} className="px-3 py-6 text-center text-slate-400"><Loader2 size={16} className="inline animate-spin" /></td></tr>}
        </tbody>
      </table>
    </div>
  );
}

// ---------- audit search ----------

function changeText(a) {
  const o = a.oldValues || {}, n = a.newValues || {};
  const keys = Object.keys({ ...o, ...n }).filter((k) => !["warningsConfirmed", "dos", "cpt"].includes(k) && JSON.stringify(o[k]) !== JSON.stringify(n[k]));
  if (!a.oldValues) return "";
  return keys.map((k) => `${k}: ${o[k] ?? "—"} → ${n[k] ?? "—"}`).join("; ");
}

function AuditTable({ rows, onOpenPosting, showPosting = true }) {
  return (
    <table className="w-full text-xs">
      <thead>
        <tr className="text-left text-slate-500 border-b border-slate-200">
          <th className="px-2 py-1.5 font-medium">When</th><th className="px-2 py-1.5 font-medium">User</th><th className="px-2 py-1.5 font-medium">Event</th>
          {showPosting && <th className="px-2 py-1.5 font-medium">Posting / check</th>}
          <th className="px-2 py-1.5 font-medium">Patient</th><th className="px-2 py-1.5 font-medium">Payer — plan</th>
          <th className="px-2 py-1.5 font-medium">Claim</th><th className="px-2 py-1.5 font-medium text-right">Amount</th>
          <th className="px-2 py-1.5 font-medium">Old → new</th><th className="px-2 py-1.5 font-medium">Reason</th>
        </tr>
      </thead>
      <tbody>
        {rows.map((a) => (
          <tr key={a.id} className="border-b border-slate-100 last:border-0 align-top">
            <td className="px-2 py-1.5 whitespace-nowrap text-slate-500">{fmtWhen(a.at)}</td>
            <td className="px-2 py-1.5">{a.actorName}</td>
            <td className="px-2 py-1.5 font-medium text-slate-700">{EVENT_LABEL[a.event] || a.event}</td>
            {showPosting && (
              <td className="px-2 py-1.5 whitespace-nowrap">
                <button className="text-teal-700 hover:underline font-mono" onClick={() => onOpenPosting?.(a.postingId)}>{a.postingRef}</button>
                <span className="block text-slate-500">#{a.checkNumber}</span>
              </td>
            )}
            <td className="px-2 py-1.5">{a.patientName}{a.patientId && <span className="block text-slate-400">{a.patientId}</span>}</td>
            <td className="px-2 py-1.5">{payerPlan(a.payerName, a.planName)}</td>
            <td className="px-2 py-1.5">{a.claimId}</td>
            <td className="px-2 py-1.5 text-right whitespace-nowrap">{a.amountCents == null ? "" : usd(a.amountCents)}</td>
            <td className="px-2 py-1.5 text-slate-600 max-w-xs break-words">{changeText(a)}</td>
            <td className="px-2 py-1.5 text-slate-600 max-w-[14rem] break-words">{a.reason}</td>
          </tr>
        ))}
        {rows.length === 0 && <tr><td colSpan={10} className="px-2 py-6 text-center text-slate-400">No audit entries match.</td></tr>}
      </tbody>
    </table>
  );
}

function AuditSearch({ onOpenPosting }) {
  const [f, setF] = useState({ check: "", insurance: "", patient: "", user: "", from: "", to: "" });
  const query = useDebounced(new URLSearchParams(Object.entries(f).filter(([, v]) => v)).toString(), 350);
  const [res, setRes] = useState({ key: null, rows: [], error: "" });
  useEffect(() => {
    let alive = true;
    api(`/api/check-postings/audit?${query}`)
      .then((r) => { if (alive) setRes({ key: query, rows: r.audit || [], error: "" }); })
      .catch((e) => { if (alive) setRes({ key: query, rows: [], error: e?.message || "Could not load the audit trail." }); });
    return () => { alive = false; };
  }, [query]);
  const set = (k) => (e) => setF((x) => ({ ...x, [k]: e.target.value }));
  return (
    <div className="bg-white border border-slate-200 rounded-xl">
      <div className="p-3 grid grid-cols-6 gap-2 border-b border-slate-100">
        <L label="Check #"><input className={input} value={f.check} onChange={set("check")} placeholder="12345" aria-label="Audit check number" /></L>
        <L label="Insurance / plan"><input className={input} value={f.insurance} onChange={set("insurance")} placeholder="UHC Medicare" aria-label="Audit insurance" /></L>
        <L label="Patient"><input className={input} value={f.patient} onChange={set("patient")} placeholder="Name or account" aria-label="Audit patient" /></L>
        <L label="User"><input className={input} value={f.user} onChange={set("user")} aria-label="Audit user" /></L>
        <L label="From"><input type="date" className={input} value={f.from} onChange={set("from")} /></L>
        <L label="To"><input type="date" className={input} value={f.to} onChange={set("to")} /></L>
      </div>
      {res.error ? <ErrorText>{res.error}</ErrorText> : <div className="overflow-x-auto"><AuditTable rows={res.rows} onOpenPosting={onOpenPosting} /></div>}
      <p className="text-[11px] text-slate-400 px-3 py-2">The audit trail is append-only. Up to 1,000 newest entries are shown; narrow the filters to see older ones.</p>
    </div>
  );
}

// ---------- header: add / edit ----------

function HeaderDialog({ mode, posting, insurances, isManager, onClose, onSaved, onOpenExisting }) {
  const editing = mode === "edit";
  const [f, setF] = useState(() => editing
    ? { payerInsuranceId: posting.payerInsuranceId, defaultPlan: posting.defaultPlan, method: posting.method, checkNumber: posting.checkNumber,
      checkDate: posting.checkDate, postingDate: posting.postingDate, total: centsInput(posting.totalCents), eobReference: posting.eobReference, notes: posting.notes }
    : { payerInsuranceId: "", defaultPlan: "", method: "check", checkNumber: "", checkDate: "", postingDate: today(), total: "", eobReference: "", notes: "" });
  const [reason, setReason] = useState("");
  const [override, setOverride] = useState("");
  const [overposted, setOverposted] = useState(null); // server warning, then "save anyway"
  const [dupes, setDupes] = useState({ key: "", list: [], otherPayers: 0 });
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const plans = usePlans(f.payerInsuranceId);
  const set = (k) => (e) => setF((x) => ({ ...x, [k]: e.target.value }));
  const dupKey = useDebounced(f.payerInsuranceId && f.checkNumber.trim() ? `${f.payerInsuranceId}|${f.checkNumber.trim()}` : "", 400);
  useEffect(() => {
    if (!dupKey) return undefined;
    let alive = true;
    const [payer, num] = dupKey.split("|");
    const qs = new URLSearchParams({ payerInsuranceId: payer, checkNumber: num, except: editing ? posting.id : "" });
    api(`/api/check-postings/duplicates?${qs}`)
      .then((r) => { if (alive) setDupes({ key: dupKey, list: r.duplicates || [], otherPayers: r.otherPayers || 0 }); })
      .catch(() => {});
    return () => { alive = false; };
  }, [dupKey, editing, posting?.id]);
  const dupList = dupKey && dupes.key === dupKey ? dupes.list : [];
  const otherPayers = dupKey && dupes.key === dupKey ? dupes.otherPayers : 0;
  const totalC = toCents(f.total);
  const sensitive = editing && posting.lineCount + (posting.reversedLines || 0) > 0 &&
    (totalC !== posting.totalCents || f.checkNumber.trim().toLowerCase() !== posting.checkNumber.toLowerCase() ||
      f.checkDate !== posting.checkDate || f.postingDate !== posting.postingDate);
  const willOverpost = editing && Number.isFinite(totalC) && totalC - posting.postedCents < 0;

  async function save(confirmOverposted = false) {
    setErr(""); setBusy(true);
    try {
      const body = { ...f, reason, duplicateOverrideReason: override };
      let d;
      if (editing) {
        delete body.payerInsuranceId;
        d = await api(`/api/check-postings/${posting.id}`, { method: "PATCH", body: { ...body, version: posting.version, confirmOverposted } });
      } else {
        d = await api("/api/check-postings", { method: "POST", body });
      }
      onSaved(d);
    } catch (e) {
      if (e?.body?.code === "overposted") setOverposted(e.body);
      else if (e?.body?.code === "duplicate") setDupes({ key: dupKey, list: e.body.duplicates || [], otherPayers });
      else setErr(e?.message || "Could not save.");
    }
    setBusy(false);
  }

  return (
    <Dialog title={editing ? `Edit check — ${posting.ref}` : "Add Posting — insurance check / EOB"} onClose={onClose} wide>
      <form onSubmit={(e) => { e.preventDefault(); save(false); }}>
        <div className="grid grid-cols-3 gap-3">
          <L label="Payer *" className="col-span-2">
            <select className={input} value={f.payerInsuranceId} onChange={set("payerInsuranceId")} disabled={editing} required aria-label="Payer">
              <option value="">Choose the payer…</option>
              {insurances.filter((i) => (i.status || "Active") === "Active" || i.id === f.payerInsuranceId).map((i) => <option key={i.id} value={i.id}>{i.name}</option>)}
            </select>
          </L>
          <L label="Method">
            <select className={input} value={f.method} onChange={set("method")} aria-label="Method">
              {METHODS.map(([k, l]) => <option key={k} value={k}>{l}</option>)}
            </select>
          </L>
          <L label="Default plan (optional)" className="col-span-2" hint="Used for a line when the patient has no policy with this payer. Each line can still have its own plan.">
            <input className={input} value={f.defaultPlan} onChange={set("defaultPlan")} list="cp-plans" placeholder="e.g. UHC Choice Plus" aria-label="Default plan" />
            <datalist id="cp-plans">{plans.map((p) => <option key={p} value={p} />)}</datalist>
          </L>
          <L label="Check / EFT number *"><input className={input} value={f.checkNumber} onChange={set("checkNumber")} required aria-label="Check number" /></L>
          <L label="Check date"><input type="date" className={input} value={f.checkDate} onChange={set("checkDate")} aria-label="Check date" /></L>
          <L label="Posting date *"><input type="date" className={input} value={f.postingDate} onChange={set("postingDate")} required aria-label="Posting date" /></L>
          <L label="Check total *"><input className={input} value={f.total} onChange={set("total")} inputMode="decimal" placeholder="0.00" required aria-label="Check total" /></L>
          <L label="EOB reference"><input className={input} value={f.eobReference} onChange={set("eobReference")} aria-label="EOB reference" /></L>
          <L label="Notes" className="col-span-2"><input className={input} value={f.notes} onChange={set("notes")} aria-label="Notes" /></L>
        </div>

        {dupList.length > 0 && (
          <div className="mt-3 border border-amber-300 bg-amber-50 rounded-lg p-3 text-sm">
            <p className="font-medium text-amber-800 flex items-center gap-1.5"><AlertTriangle size={14} /> This payer and check number are already entered</p>
            <ul className="mt-2 space-y-1">
              {dupList.map((d) => (
                <li key={d.id} className="flex items-center justify-between gap-2">
                  <span><span className="font-mono text-xs">{d.ref}</span> · {usd(d.totalCents)} · posted {usd(d.postedCents)} · <StatusBadge status={d.displayStatus} /> · {d.createdByName}</span>
                  {onOpenExisting && <button type="button" className={plain} onClick={() => onOpenExisting(d.id)}>Open / resume</button>}
                </li>
              ))}
            </ul>
            {isManager ? (
              <L label="Override reason (to enter it again anyway)" className="mt-3">
                <input className={input} value={override} onChange={(e) => setOverride(e.target.value)} placeholder="e.g. Payer reissued the same check number" aria-label="Duplicate override reason" />
              </L>
            ) : <p className="text-xs text-amber-800 mt-2">Only an administrator or manager can enter the same check twice.</p>}
          </div>
        )}
        {dupList.length === 0 && otherPayers > 0 && (
          <p className="mt-3 text-xs text-slate-500">This check number is also used by {otherPayers} posting(s) from a different payer. That is allowed.</p>
        )}
        {willOverpost && !overposted && (
          <p className="mt-3 text-sm text-rose-700 bg-rose-50 border border-rose-200 rounded-lg px-3 py-2">
            {usd(posting.postedCents)} is already posted, so this total would leave the check overposted by {usd(posting.postedCents - totalC)}. It can be saved with a reason, but not closed.
          </p>
        )}
        {sensitive && (
          <L label="Reason for the change *" className="mt-3" hint="Lines are already posted on this check. Posted lines are not changed.">
            <textarea className={input} rows={2} value={reason} onChange={(e) => setReason(e.target.value)} required aria-label="Reason for the change" />
          </L>
        )}
        {overposted && (
          <div className="mt-3 border border-rose-300 bg-rose-50 rounded-lg p-3 text-sm text-rose-800">
            <p>{overposted.error}</p>
            {!reason.trim() && <p className="text-xs mt-1">Enter a reason above first.</p>}
            <button type="button" className={`${danger} mt-2`} disabled={busy || !reason.trim()} onClick={() => save(true)}>Save overposted total</button>
          </div>
        )}
        <ErrorText>{err}</ErrorText>
        <div className="flex justify-end gap-2 mt-4">
          <button type="button" className={plain} onClick={onClose}>Cancel</button>
          <button type="submit" className={primary} disabled={busy || (dupList.length > 0 && !override.trim())}>
            {busy && <Loader2 size={14} className="inline animate-spin mr-1" />}{editing ? "Save changes" : "Create and start posting"}
          </button>
        </div>
      </form>
    </Dialog>
  );
}

// ---------- one posting ----------

function useDetail(id) {
  const [rev, setRev] = useState(0);
  const [state, setState] = useState({ key: "", data: null, error: "" });
  const key = `${id}#${rev}`;
  useEffect(() => {
    let alive = true;
    api(`/api/check-postings/${encodeURIComponent(id)}`)
      .then((d) => { if (alive) setState({ key, data: d, error: "" }); })
      .catch((e) => { if (alive) setState((s) => ({ key, data: s.data, error: e?.message || "Could not load the posting." })); });
    return () => { alive = false; };
  }, [id, key]);
  // Other billers may be posting the same check: refresh while it is on screen.
  useEffect(() => {
    const t = setInterval(() => { if (document.visibilityState === "visible") setRev((n) => n + 1); }, 30000);
    return () => clearInterval(t);
  }, []);
  return {
    data: state.data, error: state.error, loading: state.key !== key,
    reload: () => setRev((n) => n + 1),
    replace: (d) => setState({ key, data: d, error: "" }),
  };
}

function PostingView({ id, onBack, charges, claims, policies, insurances, isManager, hasOpenBatch, onOpenLedger, onOpenPosting }) {
  const { data, error, loading, reload, replace } = useDetail(id);
  const [dialog, setDialog] = useState(null); // {kind, line?}
  const [patient, setPatient] = useState(null);
  const [notice, setNotice] = useState(null);
  const [showAudit, setShowAudit] = useState(false);
  const searchRef = useRef(null);

  if (!data) {
    return (
      <div>
        <button className={plain} onClick={onBack}><ArrowLeft size={14} className="inline mr-1" />All postings</button>
        <div className="mt-6 text-center text-slate-400">{error ? <ErrorText>{error}</ErrorText> : <Loader2 className="inline animate-spin" />}</div>
      </div>
    );
  }
  const p = data.posting;
  const closed = p.status === "closed";
  const after = (d, msg) => { replace(d); if (msg) setNotice(msg); };

  return (
    <div>
      {/* A. sticky check summary */}
      <div className="sticky top-0 z-20 -mx-1 px-1 pt-1 pb-3 bg-slate-50">
        <div className="bg-white border border-slate-200 rounded-xl shadow-sm p-3">
          <div className="flex items-start gap-4 flex-wrap">
            <button className="text-slate-500 hover:text-slate-800 mt-1" onClick={onBack} title="All postings" aria-label="All postings"><ArrowLeft size={18} /></button>
            <div className="min-w-[12rem]">
              <div className="text-xs text-slate-400 font-mono">{p.ref}</div>
              <div className="font-semibold text-slate-800">{p.payerName}</div>
              <div className="text-sm text-slate-600">{METHOD_LABEL[p.method]} #{p.checkNumber}{p.eobReference && <span className="text-slate-400"> · EOB {p.eobReference}</span>}</div>
            </div>
            <Summary label="Check date" value={fmtDate(p.checkDate)} />
            <Summary label="Posting date" value={fmtDate(p.postingDate)} />
            <Summary label="Check total" value={usd(p.totalCents)} strong />
            <Summary label="Posted" value={usd(p.postedCents)} tone="text-emerald-700" />
            <Summary label="Remaining" value={usd(p.remainingCents)} strong
              tone={p.remainingCents < 0 ? "text-rose-600" : p.remainingCents > 0 ? "text-amber-700" : "text-emerald-700"} />
            <Summary label="Lines" value={p.lineCount} />
            <div className="pt-3"><StatusBadge status={p.displayStatus} /></div>
            <div className="ml-auto flex items-center gap-2 flex-wrap">
              {!closed && <button className={plain} onClick={() => setDialog({ kind: "header" })}><Pencil size={13} className="inline mr-1" />Edit Check</button>}
              {!closed && <button className={primary} onClick={() => setDialog({ kind: "close" })}><Lock size={13} className="inline mr-1 -mt-0.5" />Close / Finish</button>}
              {closed && isManager && <button className={plain} onClick={() => setDialog({ kind: "reopen" })}><RotateCcw size={13} className="inline mr-1" />Reopen</button>}
              <ReportButtons data={data} />
            </div>
          </div>
          {p.displayStatus === "overposted" && (
            <p className="mt-2 text-xs text-rose-700 bg-rose-50 border border-rose-200 rounded px-2 py-1">
              Overposted by {usd(-p.remainingCents)}: more has been posted than the check total. Correct the total or reverse a line; it cannot be closed like this.
            </p>
          )}
          {closed && (
            <p className="mt-2 text-xs text-slate-600 bg-slate-50 border border-slate-200 rounded px-2 py-1">
              Closed by {p.closedByName} on {fmtWhen(p.closedAt)} — read-only.{p.unappliedCents ? ` Closed with ${usd(p.unappliedCents)} unapplied: ${p.unappliedReason}` : ""}
              {!isManager && " An administrator or manager can reopen it."}
            </p>
          )}
        </div>
      </div>

      {notice && (
        <div className={`mb-3 text-sm rounded-lg px-3 py-2 border flex items-start gap-2 ${notice.tone === "warn" ? "bg-amber-50 border-amber-200 text-amber-800" : "bg-emerald-50 border-emerald-200 text-emerald-800"}`}>
          <CheckCircle2 size={15} className="mt-0.5 shrink-0" /><span className="flex-1">{notice.text}</span>
          <button onClick={() => setNotice(null)} aria-label="Dismiss"><X size={14} /></button>
        </div>
      )}

      {!closed && (
        <>
          {!hasOpenBatch && (
            <p className="mb-3 text-xs text-amber-700 bg-amber-50 border border-amber-200 rounded-lg px-3 py-2">
              <AlertTriangle size={13} className="inline mr-1" />Open your batch (top-right of the header) before posting lines.
            </p>
          )}
          {/* B. patient search */}
          <PatientSearch inputRef={searchRef} selected={patient} onSelect={setPatient} />
          {/* C. payment entry */}
          {patient && (
            <PaymentEntry key={patient.id} posting={p} lines={data.lines} patient={patient} charges={charges} claims={claims} policies={policies}
              insurances={insurances} onCancel={() => setPatient(null)}
              onPosted={(d) => {
                const v = d.variance;
                const meta = v && STATUS_META[v.status];
                after(d, {
                  text: `Posted for ${patient.name}. Remaining on the check: ${usd(d.posting.remainingCents)}.${meta ? ` Contract check: ${meta.label}${v.varianceCents ? ` ${usd(Math.abs(v.varianceCents))}` : ""}.` : ""}${d.varianceError ? ` (Contract check not saved: ${d.varianceError})` : ""}`,
                  tone: v && (v.status === "UNDERPAID" || v.status === "OVERPAID") ? "warn" : "ok",
                });
                // Clear only the entry area and go back to the patient search for the next one.
                setPatient(null);
              }} />
          )}
        </>
      )}

      {/* D. posted patients */}
      <PostedLines data={data} closed={closed} onView={(l) => setDialog({ kind: "view", line: l })} onEdit={(l) => setDialog({ kind: "edit", line: l })}
        onReverse={(l) => setDialog({ kind: "reverse", line: l })} onOpenLedger={onOpenLedger} loading={loading} onReload={reload} />

      <div className="mt-4 bg-white border border-slate-200 rounded-xl">
        <button className="w-full text-left px-4 py-2.5 text-sm font-medium text-slate-700 flex items-center gap-2" onClick={() => setShowAudit((x) => !x)}>
          <History size={14} /> Edit and audit history ({data.audit.length}) <span className="ml-auto text-slate-400">{showAudit ? "▾" : "▸"}</span>
        </button>
        {showAudit && <div className="overflow-x-auto border-t border-slate-100"><AuditTable rows={data.audit} showPosting={false} /></div>}
      </div>

      {dialog?.kind === "header" && (
        <HeaderDialog mode="edit" posting={{ ...p, reversedLines: data.totals.reversedLines }} insurances={insurances} isManager={isManager}
          onClose={() => setDialog(null)} onSaved={(d) => { setDialog(null); after(d, { text: "Check details saved. Posted lines were not changed.", tone: "ok" }); }}
          onOpenExisting={(oid) => { setDialog(null); onOpenPosting(oid); }} />
      )}
      {dialog?.kind === "close" && (
        <CloseDialog posting={p} isManager={isManager} onClose={() => setDialog(null)}
          onEditTotal={() => setDialog({ kind: "header" })}
          onClosed={(d) => { setDialog(null); after(d, { text: `${p.ref} closed. It is now read-only.`, tone: "ok" }); }} />
      )}
      {dialog?.kind === "reopen" && (
        <ReasonDialog title={`Reopen ${p.ref}`} label="Reason for reopening *" action="Reopen posting" onClose={() => setDialog(null)}
          submit={(reason) => api(`/api/check-postings/${p.id}/reopen`, { method: "POST", body: { reason } })}
          onDone={(d) => { setDialog(null); after(d, { text: `${p.ref} reopened.`, tone: "ok" }); }} />
      )}
      {dialog?.kind === "view" && <LineView line={dialog.line} audit={data.audit.filter((a) => a.lineId === dialog.line.id)} onClose={() => setDialog(null)} />}
      {dialog?.kind === "edit" && (
        <LineEditDialog posting={p} line={dialog.line} policies={policies} insurances={insurances} charges={charges} onClose={() => setDialog(null)}
          onSaved={(d) => { setDialog(null); after(d, { text: "Line corrected. Totals recalculated.", tone: "ok" }); }} />
      )}
      {dialog?.kind === "reverse" && (
        <ReasonDialog title={`Reverse ${dialog.line.patientName} · ${dialog.line.cpt} · ${usd(dialog.line.paidCents)}`}
          label="Reason for reversing *" action="Reverse line" danger
          intro="The line stays on the posting as Reversed, and a Debit is added to the patient's ledger. Nothing is deleted."
          onClose={() => setDialog(null)}
          submit={(reason) => api(`/api/check-postings/${p.id}/lines/${dialog.line.id}/reverse`, { method: "POST", body: { reason } })}
          onDone={(d) => { setDialog(null); after(d, { text: `Line reversed. Remaining on the check: ${usd(d.posting.remainingCents)}.`, tone: "ok" }); }} />
      )}
    </div>
  );
}

function Summary({ label, value, tone = "text-slate-800", strong }) {
  return (
    <div>
      <div className="text-[11px] text-slate-400">{label}</div>
      <div className={`${strong ? "text-lg font-semibold" : "text-sm font-medium"} ${tone}`}>{value}</div>
    </div>
  );
}

function ReportButtons({ data }) {
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  async function run(format) {
    setBusy(format); setErr("");
    try { await download(`/api/check-postings/${data.posting.id}/export?format=${format}`); } catch (e) { setErr(e?.message || "Export failed."); }
    setBusy("");
  }
  return (
    <span className="flex items-center gap-1.5">
      <button className={plain} onClick={() => printReport(data)} title="Print the posting report"><Printer size={13} className="inline mr-1" />Print</button>
      <button className={plain} disabled={!!busy} onClick={() => run("csv")}>{busy === "csv" ? <Loader2 size={13} className="inline animate-spin mr-1" /> : <Download size={13} className="inline mr-1" />}CSV</button>
      <button className={plain} disabled={!!busy} onClick={() => run("xlsx")}>{busy === "xlsx" ? <Loader2 size={13} className="inline animate-spin mr-1" /> : <FileSpreadsheet size={13} className="inline mr-1" />}Excel</button>
      {err && <span className="text-xs text-rose-700">{err}</span>}
    </span>
  );
}

// ---------- B. patient search ----------

function PatientSearch({ inputRef, selected, onSelect }) {
  const [q, setQ] = useState("");
  const [active, setActive] = useState(0);
  const dq = useDebounced(q.trim(), 200);
  const [res, setRes] = useState({ q: "", rows: [], error: "" });
  useEffect(() => {
    if (dq.length < 2) return undefined;
    let alive = true;
    api(`/api/check-postings/patient-search?q=${encodeURIComponent(dq)}`)
      .then((r) => { if (alive) setRes({ q: dq, rows: r.patients || [], error: "" }); })
      .catch((e) => { if (alive) setRes({ q: dq, rows: [], error: e?.message || "Search failed." }); });
    return () => { alive = false; };
  }, [dq]);
  // Back to the search box whenever the entry area is cleared (after each posted line).
  useEffect(() => { if (!selected) inputRef.current?.focus(); }, [selected, inputRef]);
  const rows = dq.length >= 2 && res.q === dq ? res.rows : [];
  const open = !selected && q.trim().length >= 2;
  function pick(pt) { onSelect(pt); setQ(""); setActive(0); }
  return (
    <div className="bg-white border border-slate-200 rounded-xl p-3 mb-3">
      <div className="text-xs font-medium text-slate-500 mb-1">Find patient</div>
      <div className="relative">
        <Search size={15} className="absolute left-3 top-2.5 text-slate-400" />
        <input ref={inputRef} autoFocus className={`${input} pl-9 py-2`} value={selected ? "" : q} disabled={!!selected}
          placeholder={selected ? `${selected.name} (${selected.id}) selected` : "Account number, partial name, DOB (MM/DD/YYYY) or claim number"}
          aria-label="Find patient"
          onChange={(e) => { setQ(e.target.value); setActive(0); }}
          onKeyDown={(e) => {
            if (!rows.length) return;
            if (e.key === "ArrowDown") { e.preventDefault(); setActive((a) => Math.min(rows.length - 1, a + 1)); }
            if (e.key === "ArrowUp") { e.preventDefault(); setActive((a) => Math.max(0, a - 1)); }
            if (e.key === "Enter") { e.preventDefault(); pick(rows[active]); }
            if (e.key === "Escape") setQ("");
          }} />
        {open && (
          <div className="absolute z-30 left-0 right-0 mt-1 bg-white border border-slate-200 rounded-lg shadow-lg max-h-80 overflow-y-auto" role="listbox">
            {rows.map((pt, i) => (
              <button key={pt.id} role="option" aria-selected={i === active} onMouseEnter={() => setActive(i)} onClick={() => pick(pt)}
                className={`w-full text-left px-3 py-2 text-sm grid grid-cols-[1.6fr_1fr_1fr_1fr_1.8fr] gap-2 border-b border-slate-50 last:border-0 ${i === active ? "bg-teal-50" : "hover:bg-slate-50"}`}>
                <span className="font-medium text-slate-800">{pt.name}{pt.matchedClaim && <span className="block text-[11px] text-slate-500">Claim {pt.matchedClaim}</span>}</span>
                <span className="text-slate-600 font-mono text-xs pt-0.5">{pt.id}</span>
                <span className="text-slate-600">{fmtDate(pt.dob)}</span>
                <span className={pt.balanceCents > 0 ? "text-rose-600" : "text-slate-600"}>{usd(pt.balanceCents)}<span className="block text-[11px] text-slate-400">{pt.openLines} open</span></span>
                <span className="text-slate-600 text-xs pt-0.5">{pt.primaryInsurance || "Self-pay"}</span>
              </button>
            ))}
            {rows.length === 0 && <div className="px-3 py-3 text-sm text-slate-400">{res.error || (res.q === dq ? "No patients match." : "Searching…")}</div>}
          </div>
        )}
      </div>
    </div>
  );
}

// ---------- C. payment entry ----------

/** Plan choices for a line: the patient's own policies, then other plans of the check's payer. */
function usePlanOptions(posting, patientId, policies, insurances) {
  const payerPlans = usePlans(posting.payerInsuranceId);
  return useMemo(() => {
    const masterByName = new Map(insurances.map((i) => [String(i.name || "").trim().toLowerCase(), i]));
    const sameAsCheck = (insId, name) => (insId ? insId === posting.payerInsuranceId : String(name || "").trim().toLowerCase() === posting.payerName.trim().toLowerCase());
    const out = [];
    policies.filter((pol) => pol.patientId === patientId).forEach((pol) => {
      const insId = pol.insuranceId || masterByName.get(String(pol.insuranceCompany || "").trim().toLowerCase())?.id || "";
      out.push({
        key: `pol:${pol.id}`, policyId: pol.id, insuranceId: insId, payerName: pol.insuranceCompany, planName: pol.planName || "",
        label: `${payerPlan(pol.insuranceCompany, pol.planName)}${pol.priority ? ` · ${pol.priority}` : ""}${pol.status && pol.status !== "Active" ? " (inactive)" : ""}`,
        same: sameAsCheck(insId, pol.insuranceCompany), active: pol.status === "Active", priority: pol.priority,
      });
    });
    const have = new Set(out.filter((o) => o.same).map((o) => (o.planName || "").toLowerCase()));
    payerPlans.filter((pl) => !have.has(pl.toLowerCase())).forEach((pl) => out.push({
      key: `plan:${pl}`, insuranceId: posting.payerInsuranceId, payerName: posting.payerName, planName: pl, label: `${payerPlan(posting.payerName, pl)} (not on the patient's coverage)`, same: true,
    }));
    if (!out.some((o) => o.same)) {
      out.push({ key: "payer", insuranceId: posting.payerInsuranceId, payerName: posting.payerName, planName: posting.defaultPlan || "",
        label: `${payerPlan(posting.payerName, posting.defaultPlan)} (check's payer)`, same: true });
    }
    return out.sort((a, b) => Number(b.same) - Number(a.same) || Number(!!b.active) - Number(!!a.active));
  }, [posting.payerInsuranceId, posting.payerName, posting.defaultPlan, patientId, policies, insurances, payerPlans]);
}

function defaultPlanKey(options, charge) {
  const own = options.find((o) => o.policyId && o.policyId === charge?.chargeInsuranceId && o.same);
  if (own) return own.key;
  const primary = options.find((o) => o.same && o.active && o.priority === "Primary") || options.find((o) => o.same && o.active) || options.find((o) => o.same);
  return primary ? primary.key : options[0]?.key || "";
}

const EMPTY_AMOUNTS = { allowed: "", paid: "", deductible: "", copay: "", coinsurance: "", contractual: "", otherAdj: "", otherAdjReason: "", denialCodes: "", remarkCodes: "", notes: "" };

function AmountFields({ f, set, billedCents, balanceCents: bal, onUseContractual }) {
  const a = Object.fromEntries(["allowed", "paid", "deductible", "copay", "coinsurance", "contractual", "otherAdj"].map((k) => [k, toCents(f[k])]));
  const pr = a.deductible + a.copay + a.coinsurance;
  const mismatch = f.allowed !== "" && Number.isFinite(a.allowed) && a.paid + pr !== a.allowed;
  const suggested = f.allowed !== "" && Number.isFinite(a.allowed) ? Math.max(0, Math.min(billedCents - a.allowed, bal - a.paid)) : 0;
  const after = bal - a.paid - a.contractual - a.otherAdj;
  const money = (k, label, extra) => (
    <L label={label}><input className={input} inputMode="decimal" value={f[k]} onChange={set(k)} placeholder="0.00" aria-label={label} {...extra} /></L>
  );
  return (
    <>
      <div className="grid grid-cols-4 gap-2.5">
        {money("allowed", "Allowed")}
        {money("paid", "Paid *")}
        {money("deductible", "Deductible")}
        {money("copay", "Copay")}
        {money("coinsurance", "Coinsurance")}
        <L label="Contractual adjustment">
          <input className={input} inputMode="decimal" value={f.contractual} onChange={set("contractual")} placeholder="0.00" aria-label="Contractual adjustment" />
          {suggested > 0 && toCents(f.contractual) !== suggested && (
            <button type="button" className="text-[11px] text-teal-700 hover:underline mt-0.5" onClick={() => onUseContractual(centsInput(suggested))}>Use {usd(suggested)} (billed − allowed)</button>
          )}
        </L>
        {money("otherAdj", "Other adjustment")}
        <L label="Other adjustment reason"><input className={input} value={f.otherAdjReason} onChange={set("otherAdjReason")} disabled={!toCents(f.otherAdj)} aria-label="Other adjustment reason" /></L>
        <L label="Denial / CARC codes"><input className={input} value={f.denialCodes} onChange={set("denialCodes")} placeholder="CO-45, PR-1" aria-label="Denial codes" /></L>
        <L label="Remark / RARC codes"><input className={input} value={f.remarkCodes} onChange={set("remarkCodes")} placeholder="N130" aria-label="Remark codes" /></L>
        <L label="Line note" className="col-span-2"><input className={input} value={f.notes} onChange={set("notes")} aria-label="Line note" /></L>
      </div>
      <div className="flex items-center gap-4 text-xs mt-2 text-slate-500">
        <span>Patient responsibility {usd(Number.isFinite(pr) ? pr : 0)}</span>
        <span>Line balance after posting <b className={after < 0 ? "text-violet-700" : "text-slate-700"}>{Number.isFinite(after) ? usd(after) : "—"}</b></span>
        {mismatch && <span className="text-amber-700"><AlertTriangle size={12} className="inline -mt-0.5" /> Paid + deductible + copay + coinsurance ≠ allowed</span>}
      </div>
    </>
  );
}

function PlanSelect({ options, value, onChange, posting }) {
  const chosen = options.find((o) => o.key === value);
  return (
    <L label="Insurance plan for this line *" hint={chosen && !chosen.same ? undefined : "Plans of the check's payer are listed first."}>
      <select className={input} value={value} onChange={(e) => onChange(e.target.value)} aria-label="Insurance plan">
        {options.some((o) => o.same) && <optgroup label={`${posting.payerName} (this check's payer)`}>{options.filter((o) => o.same).map((o) => <option key={o.key} value={o.key}>{o.label}</option>)}</optgroup>}
        {options.some((o) => !o.same) && <optgroup label="Other payers">{options.filter((o) => !o.same).map((o) => <option key={o.key} value={o.key}>{o.label}</option>)}</optgroup>}
      </select>
    </L>
  );
}

function planBody(o) {
  if (!o) return {};
  if (o.policyId) return { policyId: o.policyId };
  return { insuranceId: o.insuranceId, planName: o.planName };
}

function WarningsBox({ warnings, note, setNote, onConfirm, onCancel, busy }) {
  const needsNote = warnings.some((w) => w.code === "sum");
  return (
    <div className="mt-3 border border-amber-300 bg-amber-50 rounded-lg p-3 text-sm text-amber-900">
      <p className="font-medium flex items-center gap-1.5"><AlertTriangle size={14} /> Check before posting</p>
      <ul className="list-disc ml-5 mt-1 space-y-0.5">{warnings.map((w) => <li key={w.code}>{w.message}</li>)}</ul>
      {needsNote && (
        <L label="Note explaining the difference *" className="mt-2">
          <input className={input} value={note} onChange={(e) => setNote(e.target.value)} aria-label="Override note" />
        </L>
      )}
      <div className="flex gap-2 mt-2">
        <button type="button" className={primary} disabled={busy || (needsNote && !note.trim())} onClick={onConfirm}>Confirm and continue</button>
        <button type="button" className={plain} onClick={onCancel}>Go back</button>
      </div>
    </div>
  );
}

function PaymentEntry({ posting, lines, patient, charges, claims, policies, insurances, onCancel, onPosted }) {
  const open = useMemo(() => charges.filter((c) => c.patientId === patient.id && balanceCents(c) > 0)
    .sort((a, b) => String(b.dos).localeCompare(String(a.dos))), [charges, patient.id]);
  const [chargeId, setChargeId] = useState(() => {
    if (patient.matchedClaim) {
      const cl = claims.find((x) => x.id === patient.matchedClaim);
      if (cl) return cl.chargeId;
    }
    return open.length === 1 ? open[0].id : "";
  });
  const options = usePlanOptions(posting, patient.id, policies, insurances);
  const charge = charges.find((c) => c.id === chargeId);
  const [planKey, setPlanKey] = useState("");
  const effectiveKey = planKey || defaultPlanKey(options, charge);
  const plan = options.find((o) => o.key === effectiveKey);
  const [f, setF] = useState(EMPTY_AMOUNTS);
  const [otherOk, setOtherOk] = useState(false);
  const [warn, setWarn] = useState(null);
  const [note, setNote] = useState("");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const set = (k) => (e) => { setF((x) => ({ ...x, [k]: e.target.value })); setWarn(null); };
  const claimOf = (cid) => claims.find((cl) => cl.chargeId === cid);
  const onCheck = (cid) => lines.filter((l) => l.chargeId === cid && l.status === "posted");
  const policyLabel = (c) => {
    const pol = policies.find((x) => x.id === c.chargeInsuranceId);
    return pol ? payerPlan(pol.insuranceCompany, pol.planName) : "—";
  };

  async function post(confirm = []) {
    setErr(""); setBusy(true);
    try {
      const d = await api(`/api/check-postings/${posting.id}/lines`, {
        method: "POST",
        body: { chargeId, ...planBody(plan), ...f, sumOverrideNote: note, confirm: [...confirm, ...(otherOk ? ["otherPayer"] : [])] },
      });
      onPosted(d);
    } catch (e) {
      if (e?.body?.code === "confirm") setWarn(e.body.warnings || []);
      else setErr(e?.message || "Could not post.");
    }
    setBusy(false);
  }

  return (
    <div className="bg-white border border-teal-200 rounded-xl p-3 mb-3">
      <div className="flex items-center justify-between mb-2">
        <div className="text-sm"><span className="font-semibold text-slate-800">{patient.name}</span> <span className="text-slate-500 font-mono text-xs">{patient.id}</span>
          <span className="text-slate-500"> · DOB {fmtDate(patient.dob)} · balance {usd(patient.balanceCents)} · {patient.primaryInsurance || "Self-pay"}</span></div>
        <button className={plain} onClick={onCancel}>Change patient</button>
      </div>
      <table className="w-full text-sm mb-3">
        <thead>
          <tr className="text-left text-xs text-slate-500 border-b border-slate-200">
            <th className="px-2 py-1.5 w-8"></th><th className="px-2 py-1.5 font-medium">DOS</th><th className="px-2 py-1.5 font-medium">Claim #</th>
            <th className="px-2 py-1.5 font-medium">CPT</th><th className="px-2 py-1.5 font-medium text-right">Billed</th>
            <th className="px-2 py-1.5 font-medium text-right">Balance</th><th className="px-2 py-1.5 font-medium">Insurance</th><th className="px-2 py-1.5"></th>
          </tr>
        </thead>
        <tbody>
          {open.map((c) => (
            <tr key={c.id} className={`border-b border-slate-100 last:border-0 cursor-pointer ${c.id === chargeId ? "bg-teal-50" : "hover:bg-slate-50"}`}
              onClick={() => { setChargeId(c.id); setPlanKey(""); setWarn(null); }}>
              <td className="px-2 py-1.5"><input type="radio" readOnly checked={c.id === chargeId} aria-label={`Select ${c.cpt} ${c.dos}`} /></td>
              <td className="px-2 py-1.5">{fmtDate(c.dos)}</td>
              <td className="px-2 py-1.5 font-mono text-xs">{claimOf(c.id)?.id || "—"}</td>
              <td className="px-2 py-1.5 font-medium">{c.cpt}</td>
              <td className="px-2 py-1.5 text-right">{usd(Math.round((c.charge || 0) * 100))}</td>
              <td className="px-2 py-1.5 text-right text-rose-600">{usd(balanceCents(c))}</td>
              <td className="px-2 py-1.5 text-xs text-slate-600">{policyLabel(c)}</td>
              <td className="px-2 py-1.5 text-xs text-amber-700">{onCheck(c.id).length > 0 && "Already on this check"}</td>
            </tr>
          ))}
          {open.length === 0 && <tr><td colSpan={8} className="px-2 py-4 text-center text-slate-400">This patient has no open claim lines.</td></tr>}
        </tbody>
      </table>
      {charge && (
        <form onSubmit={(e) => { e.preventDefault(); post([]); }}>
          <div className="grid grid-cols-4 gap-2.5 mb-2.5">
            <div className="col-span-2">
              <PlanSelect options={options} value={effectiveKey} posting={posting} onChange={(k) => { setPlanKey(k); setOtherOk(false); setWarn(null); }} />
            </div>
            <div className="col-span-2 text-xs text-slate-500 pt-5">
              Posting to <b>{charge.cpt}</b> on {fmtDate(charge.dos)} · billed {usd(Math.round(charge.charge * 100))} · balance {usd(balanceCents(charge))}
            </div>
          </div>
          {plan && !plan.same && (
            <label className="flex items-start gap-2 text-sm text-amber-800 bg-amber-50 border border-amber-200 rounded-lg px-3 py-2 mb-2.5">
              <input type="checkbox" className="mt-0.5" checked={otherOk} onChange={(e) => setOtherOk(e.target.checked)} />
              <span>{payerPlan(plan.payerName, plan.planName)} is not this check's payer ({posting.payerName}). Tick to confirm this check really paid under that plan.</span>
            </label>
          )}
          <AmountFields f={f} set={set} billedCents={Math.round(charge.charge * 100)} balanceCents={balanceCents(charge)}
            onUseContractual={(v) => setF((x) => ({ ...x, contractual: v }))} />
          {warn && <WarningsBox warnings={warn} note={note} setNote={setNote} busy={busy} onCancel={() => setWarn(null)} onConfirm={() => post(warn.map((w) => w.code))} />}
          <ErrorText>{err}</ErrorText>
          {!warn && (
            <div className="flex justify-end gap-2 mt-3">
              <button type="button" className={plain} onClick={onCancel}>Cancel</button>
              <button type="submit" className={primary} disabled={busy || (plan && !plan.same && !otherOk)}>
                {busy && <Loader2 size={14} className="inline animate-spin mr-1" />}Post
              </button>
            </div>
          )}
        </form>
      )}
    </div>
  );
}

// ---------- D. posted lines ----------

function PostedLines({ data, closed, onView, onEdit, onReverse, onOpenLedger, loading, onReload }) {
  const { lines, subtotals, totals } = data;
  return (
    <div className="bg-white border border-slate-200 rounded-xl">
      <div className="px-4 py-2.5 flex items-center border-b border-slate-100">
        <h3 className="text-sm font-semibold text-slate-700">Posted patients</h3>
        <span className="text-xs text-slate-400 ml-2">{totals.lines} posted{totals.reversedLines ? ` · ${totals.reversedLines} reversed` : ""}</span>
        <button className="ml-auto text-xs text-slate-500 hover:text-slate-800" onClick={onReload}><RefreshCw size={12} className={`inline mr-1 ${loading ? "animate-spin" : ""}`} />Refresh</button>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-sm">
          <thead>
            <tr className="text-left text-xs text-slate-500 border-b border-slate-200">
              {["Patient", "DOS", "Claim", "CPT", "Payer — plan", "Allowed", "Paid", "Pt resp.", "Adj.", "Codes", "Posted by", ""].map((h, i) => (
                <th key={i} className={`px-3 py-2 font-medium ${["Allowed", "Paid", "Pt resp.", "Adj."].includes(h) ? "text-right" : ""}`}>{h}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {lines.map((l) => {
              const rev = l.status === "reversed";
              return (
                <tr key={l.id} className={`border-b border-slate-100 last:border-0 ${rev ? "text-slate-400" : ""}`}>
                  <td className="px-3 py-2">
                    <button className={`text-left ${rev ? "" : "text-slate-800 font-medium hover:text-teal-700"}`} onClick={() => onOpenLedger?.(l.patientId)} title="Open the patient's ledger">{l.patientName}</button>
                    <span className="block text-[11px] font-mono text-slate-400">{l.patientId}</span>
                  </td>
                  <td className="px-3 py-2 whitespace-nowrap">{fmtDate(l.dos)}</td>
                  <td className="px-3 py-2 font-mono text-xs">{l.claimId || "—"}</td>
                  <td className="px-3 py-2">{l.cpt}</td>
                  <td className="px-3 py-2 text-xs">{payerPlan(l.payerName, l.planName)}</td>
                  <td className="px-3 py-2 text-right">{usd(l.allowedCents)}</td>
                  <td className={`px-3 py-2 text-right font-medium ${rev ? "line-through" : "text-emerald-700"}`}>{usd(l.paidCents)}</td>
                  <td className="px-3 py-2 text-right">{usd(l.deductibleCents + l.copayCents + l.coinsuranceCents)}</td>
                  <td className="px-3 py-2 text-right">{usd(l.contractualCents + l.otherAdjCents)}</td>
                  <td className="px-3 py-2 text-xs">{[l.denialCodes, l.remarkCodes].filter(Boolean).join(" / ")}</td>
                  <td className="px-3 py-2 text-xs">{l.postedByName}<span className="block text-slate-400">{fmtWhen(l.postedAt)}</span></td>
                  <td className="px-3 py-2 whitespace-nowrap text-right">
                    {rev && <span className="text-[11px] font-medium text-rose-600 mr-2">Reversed</span>}
                    <button className="text-slate-500 hover:text-slate-800 px-1" title="View" aria-label="View line" onClick={() => onView(l)}><Eye size={15} /></button>
                    {!rev && !closed && <button className="text-slate-500 hover:text-teal-700 px-1" title="Edit (with reason)" aria-label="Edit line" onClick={() => onEdit(l)}><Pencil size={15} /></button>}
                    {!rev && !closed && <button className="text-slate-500 hover:text-rose-700 px-1" title="Reverse" aria-label="Reverse line" onClick={() => onReverse(l)}><Undo2 size={15} /></button>}
                  </td>
                </tr>
              );
            })}
            {lines.length === 0 && <tr><td colSpan={12} className="px-3 py-6 text-center text-slate-400">Nothing posted from this check yet. Find the first patient above.</td></tr>}
          </tbody>
        </table>
      </div>
      {totals.lines > 0 && (
        <div className="border-t border-slate-200 px-4 py-3 grid grid-cols-2 gap-6">
          <div>
            <div className="text-xs font-medium text-slate-500 mb-1">Subtotals by plan</div>
            <table className="w-full text-sm">
              <tbody>
                {subtotals.map((s) => (
                  <tr key={`${s.insuranceId}|${s.payerName}|${s.planName}`} className="border-b border-slate-50 last:border-0">
                    <td className="py-1">{payerPlan(s.payerName, s.planName)}</td>
                    <td className="py-1 text-right text-xs text-slate-500">{s.lines} line{s.lines === 1 ? "" : "s"}</td>
                    <td className="py-1 text-right font-medium w-28">{usd(s.paidCents)}</td>
                  </tr>
                ))}
                <tr className="border-t border-slate-200">
                  <td className="py-1.5 font-semibold">Grand total</td>
                  <td className="py-1.5 text-right text-xs text-slate-500">{totals.lines} lines</td>
                  <td className="py-1.5 text-right font-semibold">{usd(totals.paidCents)}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div className="grid grid-cols-3 gap-2 text-sm content-start">
            <Summary label="Allowed" value={usd(totals.allowedCents)} />
            <Summary label="Deductible" value={usd(totals.deductibleCents)} />
            <Summary label="Copay" value={usd(totals.copayCents)} />
            <Summary label="Coinsurance" value={usd(totals.coinsuranceCents)} />
            <Summary label="Contractual" value={usd(totals.contractualCents)} />
            <Summary label="Other adj." value={usd(totals.otherAdjCents)} />
          </div>
        </div>
      )}
    </div>
  );
}

function LineView({ line, audit, onClose }) {
  const rows = [
    ["Patient", `${line.patientName} (${line.patientId})`], ["DOS", fmtDate(line.dos)], ["Claim", line.claimId || "—"], ["CPT", line.cpt],
    ["Billed", usd(line.billedCents)], ["Payer — plan", payerPlan(line.payerName, line.planName)], ["Allowed", usd(line.allowedCents)],
    ["Paid", usd(line.paidCents)], ["Deductible", usd(line.deductibleCents)], ["Copay", usd(line.copayCents)], ["Coinsurance", usd(line.coinsuranceCents)],
    ["Contractual adjustment", usd(line.contractualCents)], ["Other adjustment", `${usd(line.otherAdjCents)}${line.otherAdjReason ? ` — ${line.otherAdjReason}` : ""}`],
    ["Denial codes", line.denialCodes || "—"], ["Remark codes", line.remarkCodes || "—"], ["Note", line.notes || "—"],
    ["Posted by", `${line.postedByName} · ${fmtWhen(line.postedAt)}`],
  ];
  if (line.sumOverrideNote) rows.push(["Amounts note", line.sumOverrideNote]);
  if (line.status === "reversed") rows.push(["Reversed", `${line.reversedByName} · ${fmtWhen(line.reversedAt)} — ${line.reversedReason}`]);
  return (
    <Dialog title={`Line — ${line.patientName} · ${line.cpt}`} onClose={onClose} wide>
      <div className="grid grid-cols-2 gap-x-6 gap-y-1.5 text-sm">
        {rows.map(([k, v]) => <div key={k}><span className="text-xs text-slate-400 block">{k}</span>{v}</div>)}
      </div>
      <h4 className="text-sm font-semibold text-slate-700 mt-4 mb-1">History of this line</h4>
      <div className="overflow-x-auto"><AuditTable rows={audit} showPosting={false} /></div>
    </Dialog>
  );
}

function LineEditDialog({ posting, line, policies, insurances, charges, onClose, onSaved }) {
  const options = usePlanOptions(posting, line.patientId, policies, insurances);
  const current = options.find((o) => (line.policyId && o.policyId === line.policyId) ||
    (!line.policyId && !o.policyId && o.insuranceId === line.insuranceId && (o.planName || "").toLowerCase() === (line.planName || "").toLowerCase()));
  const extra = current ? [] : [{ key: "current", insuranceId: line.insuranceId, payerName: line.payerName, planName: line.planName, label: `${payerPlan(line.payerName, line.planName)} (as posted)`, same: line.insuranceId === posting.payerInsuranceId, current: true }];
  const all = [...extra, ...options];
  const [planKey, setPlanKey] = useState((current || extra[0]).key);
  const plan = all.find((o) => o.key === planKey);
  const [f, setF] = useState({
    allowed: centsInput(line.allowedCents), paid: centsInput(line.paidCents), deductible: centsInput(line.deductibleCents), copay: centsInput(line.copayCents),
    coinsurance: centsInput(line.coinsuranceCents), contractual: centsInput(line.contractualCents), otherAdj: centsInput(line.otherAdjCents),
    otherAdjReason: line.otherAdjReason, denialCodes: line.denialCodes, remarkCodes: line.remarkCodes, notes: line.notes,
  });
  const [reason, setReason] = useState("");
  const [warn, setWarn] = useState(null);
  const [note, setNote] = useState(line.sumOverrideNote || "");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const set = (k) => (e) => { setF((x) => ({ ...x, [k]: e.target.value })); setWarn(null); };
  const charge = charges.find((c) => c.id === line.chargeId);
  // The balance as if this line were not posted, so the hints match what the server checks.
  const bal = charge ? balanceCents(charge) + line.paidCents + line.contractualCents + line.otherAdjCents : 0;
  const planChanged = plan && !plan.current && plan.key !== current?.key;

  async function save(confirm = []) {
    setErr(""); setBusy(true);
    try {
      const d = await api(`/api/check-postings/${posting.id}/lines/${line.id}`, {
        method: "PATCH", body: { ...f, ...(planChanged ? planBody(plan) : {}), reason, sumOverrideNote: note, confirm },
      });
      onSaved(d);
    } catch (e) {
      if (e?.body?.code === "confirm") setWarn(e.body.warnings || []);
      else setErr(e?.message || "Could not save the correction.");
    }
    setBusy(false);
  }

  return (
    <Dialog title={`Correct line — ${line.patientName} · ${line.cpt} · ${fmtDate(line.dos)}`} onClose={onClose} wide>
      <form onSubmit={(e) => { e.preventDefault(); save([]); }}>
        <div className="grid grid-cols-2 gap-3 mb-3">
          <PlanSelect options={all} value={planKey} posting={posting} onChange={(k) => { setPlanKey(k); setWarn(null); }} />
          <p className="text-xs text-slate-500 pt-5">
            Changing the plan moves this same payment to the right plan: no second payment is posted, the patient's coverage history is not changed, and the contract check is recalculated.
          </p>
        </div>
        <AmountFields f={f} set={set} billedCents={line.billedCents} balanceCents={bal} onUseContractual={(v) => setF((x) => ({ ...x, contractual: v }))} />
        <L label="Reason for the correction *" className="mt-3">
          <textarea className={input} rows={2} value={reason} onChange={(e) => setReason(e.target.value)} required aria-label="Reason for the correction" />
        </L>
        {warn && <WarningsBox warnings={warn} note={note} setNote={setNote} busy={busy} onCancel={() => setWarn(null)} onConfirm={() => save(warn.map((w) => w.code))} />}
        <ErrorText>{err}</ErrorText>
        {!warn && (
          <div className="flex justify-end gap-2 mt-4">
            <button type="button" className={plain} onClick={onClose}>Cancel</button>
            <button type="submit" className={primary} disabled={busy || !reason.trim()}>{busy && <Loader2 size={14} className="inline animate-spin mr-1" />}Save correction</button>
          </div>
        )}
      </form>
    </Dialog>
  );
}

// ---------- close / reopen / reverse ----------

function ReasonDialog({ title, label, action, intro, danger: isDanger, onClose, submit, onDone }) {
  const [reason, setReason] = useState("");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  async function go(e) {
    e.preventDefault();
    setErr(""); setBusy(true);
    try { onDone(await submit(reason)); } catch (x) { setErr(x?.message || "Could not save."); }
    setBusy(false);
  }
  return (
    <Dialog title={title} onClose={onClose}>
      <form onSubmit={go}>
        {intro && <p className="text-sm text-slate-600 mb-3">{intro}</p>}
        <L label={label}><textarea className={input} rows={3} value={reason} onChange={(e) => setReason(e.target.value)} required autoFocus aria-label={label} /></L>
        <ErrorText>{err}</ErrorText>
        <div className="flex justify-end gap-2 mt-4">
          <button type="button" className={plain} onClick={onClose}>Cancel</button>
          <button type="submit" className={isDanger ? danger : primary} disabled={busy || !reason.trim()}>{action}</button>
        </div>
      </form>
    </Dialog>
  );
}

function CloseDialog({ posting: p, isManager, onClose, onEditTotal, onClosed }) {
  const [unapplied, setUnapplied] = useState(false);
  const [reason, setReason] = useState("");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  async function close(withUnapplied) {
    setErr(""); setBusy(true);
    try {
      onClosed(await api(`/api/check-postings/${p.id}/close`, { method: "POST", body: { unapplied: withUnapplied, reason } }));
    } catch (e) { setErr(e?.message || "Could not close."); }
    setBusy(false);
  }
  if (p.remainingCents < 0) {
    return (
      <Dialog title="This posting cannot be closed" onClose={onClose}>
        <p className="text-sm text-rose-700">It is overposted by {usd(-p.remainingCents)}: {usd(p.postedCents)} is posted against a check total of {usd(p.totalCents)}. Correct the check total or reverse the wrong line first.</p>
        <div className="flex justify-end gap-2 mt-4">
          <button className={plain} onClick={onClose}>Continue posting</button>
          <button className={primary} onClick={onEditTotal}>Edit check total</button>
        </div>
      </Dialog>
    );
  }
  if (p.remainingCents === 0) {
    return (
      <Dialog title={`Close ${p.ref}?`} onClose={onClose}>
        <p className="text-sm text-slate-600">The check is balanced: {usd(p.postedCents)} posted of {usd(p.totalCents)}. Closing locks it; only an administrator or manager can reopen it.</p>
        <ErrorText>{err}</ErrorText>
        <div className="flex justify-end gap-2 mt-4">
          <button className={plain} onClick={onClose}>Cancel</button>
          <button className={primary} disabled={busy} onClick={() => close(false)}><Lock size={13} className="inline mr-1 -mt-0.5" />Close posting</button>
        </div>
      </Dialog>
    );
  }
  return (
    <Dialog title={`${usd(p.remainingCents)} is not applied yet`} onClose={onClose}>
      <p className="text-sm text-slate-600">{usd(p.postedCents)} of the {usd(p.totalCents)} check is posted. What would you like to do?</p>
      <div className="grid gap-2 mt-3">
        <button className={`${plain} text-left`} onClick={onClose}><b>Continue posting</b><span className="block text-xs text-slate-500">Go back and post the remaining patients.</span></button>
        <button className={`${plain} text-left`} onClick={onEditTotal}><b>Edit check total</b><span className="block text-xs text-slate-500">If the total was keyed wrong.</span></button>
        <button className={`${plain} text-left`} disabled={!isManager} onClick={() => setUnapplied(true)}>
          <b>Close with unapplied amount</b>
          <span className="block text-xs text-slate-500">{isManager ? "Leaves the remaining amount unapplied, with a reason." : "Only an administrator or manager can do this."}</span>
        </button>
      </div>
      {unapplied && (
        <div className="mt-3">
          <L label={`Reason for leaving ${usd(p.remainingCents)} unapplied *`}>
            <textarea className={input} rows={2} value={reason} onChange={(e) => setReason(e.target.value)} autoFocus aria-label="Unapplied reason" />
          </L>
          <div className="flex justify-end mt-2">
            <button className={danger} disabled={busy || !reason.trim()} onClick={() => close(true)}>Close with {usd(p.remainingCents)} unapplied</button>
          </div>
        </div>
      )}
      <ErrorText>{err}</ErrorText>
    </Dialog>
  );
}
