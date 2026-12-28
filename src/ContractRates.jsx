// Settings → Contracted Rates: the fee schedule, bundle rates, import, copy forward, the variance
// tolerance, and the change history.
//
// Super Admin and Manager can change anything here; billers see the rates read-only. The server
// enforces the same rule: hiding the buttons is only for clarity.

import { useCallback, useEffect, useMemo, useState } from "react";
import { Copy, Download, Loader2, Pencil, Plus, Upload, X } from "lucide-react";
import { api, apiBlob, apiUpload } from "./firebase/apiClient";
import { usePlans } from "./contractVarianceUtils";

const input = "w-full border border-slate-300 rounded-lg px-2.5 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-teal-500 focus:border-teal-500 disabled:bg-slate-50";
const primary = "text-sm rounded-lg px-3.5 py-2 bg-teal-600 text-white font-medium hover:bg-teal-700 disabled:opacity-50";
const plain = "text-sm rounded-lg px-3 py-1.5 border border-slate-200 text-slate-700 bg-white hover:bg-slate-50 disabled:opacity-50";

const RATE_TYPES = [["fixed", "Fixed amount"], ["pct_medicare", "% of Medicare"], ["pct_billed", "% of billed charge"]];
const UNIT_BASIS = [["per_unit", "Per unit (rate × units)"], ["per_visit", "Per visit / case (once)"]];

function Field({ label, hint, children, className = "" }) {
  return (
    <label className={`block ${className}`}>
      <span className="block text-xs font-medium text-slate-600 mb-1">{label}</span>
      {children}
      {hint && <span className="block text-[11px] text-slate-400 mt-0.5">{hint}</span>}
    </label>
  );
}

function Notice({ tone = "info", children }) {
  const cls = {
    info: "bg-slate-50 border-slate-200 text-slate-600", warn: "bg-amber-50 border-amber-200 text-amber-800",
    error: "bg-rose-50 border-rose-200 text-rose-700", ok: "bg-emerald-50 border-emerald-200 text-emerald-700",
  }[tone];
  return <div className={`text-sm border rounded-lg px-3 py-2 ${cls}`}>{children}</div>;
}

function Modal({ title, onClose, children, wide }) {
  return (
    <div className="fixed inset-0 bg-slate-900/40 flex items-start justify-center z-50 p-4 overflow-y-auto">
      <div className={`bg-white rounded-xl shadow-xl w-full ${wide ? "max-w-5xl" : "max-w-2xl"} my-8`} role="dialog" aria-label={title}>
        <div className="flex items-center justify-between px-5 py-3 border-b border-slate-200">
          <h3 className="font-semibold text-slate-800">{title}</h3>
          <button onClick={onClose} className="text-slate-400 hover:text-slate-600" aria-label="Close"><X size={18} /></button>
        </div>
        <div className="p-5">{children}</div>
      </div>
    </div>
  );
}

const STATUS_CLS = {
  valid: "bg-emerald-50 text-emerald-700 border-emerald-200", duplicate: "bg-slate-100 text-slate-600 border-slate-300",
  overlap: "bg-amber-50 text-amber-800 border-amber-200", invalid: "bg-rose-50 text-rose-700 border-rose-200",
};
const Pill = ({ status }) => <span className={`px-1.5 py-0.5 text-[11px] rounded border ${STATUS_CLS[status] || ""}`}>{status}</span>;

function PayerSelect({ value, onChange, insurers, allLabel, disabled }) {
  return (
    <select className={input} value={value} onChange={(e) => onChange(e.target.value)} disabled={disabled}>
      <option value="">{allLabel || "Choose a payer"}</option>
      {insurers.map((i) => <option key={i.id} value={i.id}>{i.name}{i.payerId ? ` (${i.payerId})` : ""}</option>)}
    </select>
  );
}

async function download(path) {
  const { blob, filename } = await apiBlob(path, { method: "GET" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url; a.download = filename; document.body.appendChild(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}

// ---------- rates ----------

const blankRate = { insuranceId: "", planName: "", cpt: "", modifier: "", pos: "", providerNpi: "", rateType: "fixed", amount: "",
  medicareAmount: "", percent: "", unitBasis: "per_unit", effectiveStart: "", effectiveEnd: "", active: true, notes: "", contractRef: "" };

function RateForm({ rate, insurers, onClose, onSaved }) {
  const [f, setF] = useState(() => (rate ? { ...blankRate, ...rate, amount: rate.amount, medicareAmount: rate.medicareAmount === "0.00" ? "" : rate.medicareAmount,
    percent: rate.percent === "0.00" ? "" : rate.percent } : blankRate));
  const [errors, setErrors] = useState([]);
  const [busy, setBusy] = useState(false);
  const plans = usePlans(f.insuranceId);
  const set = (k) => (e) => setF({ ...f, [k]: e.target.type === "checkbox" ? e.target.checked : e.target.value });
  async function save(e) {
    e.preventDefault();
    setBusy(true); setErrors([]);
    try {
      await api(rate ? `/api/contract-rates/${encodeURIComponent(rate.id)}` : "/api/contract-rates", { method: rate ? "PUT" : "POST", body: f });
      onSaved();
    } catch (err) {
      setErrors(err?.body?.errors || [err?.message || "Could not save."]);
    }
    setBusy(false);
  }
  return (
    <Modal title={rate ? `Edit rate ${rate.cpt}` : "Add contracted rate"} onClose={onClose}>
      <form onSubmit={save} className="space-y-3">
        <div className="grid grid-cols-2 gap-3">
          <Field label="Payer *"><PayerSelect value={f.insuranceId} onChange={(v) => setF({ ...f, insuranceId: v })} insurers={insurers} /></Field>
          <Field label="Plan" hint="Leave blank to apply to every plan of this payer.">
            <input className={input} list="cr-plans" value={f.planName} onChange={set("planName")} />
            <datalist id="cr-plans">{plans.map((p) => <option key={p} value={p} />)}</datalist>
          </Field>
          <Field label="CPT / HCPCS *"><input className={input} value={f.cpt} onChange={set("cpt")} maxLength={5} /></Field>
          <Field label="Modifier" hint="Blank = any modifier."><input className={input} value={f.modifier} onChange={set("modifier")} maxLength={2} /></Field>
          <Field label="Place of service" hint="Blank = any POS."><input className={input} value={f.pos} onChange={set("pos")} maxLength={2} /></Field>
          <Field label="Provider NPI" hint="Blank = every provider."><input className={input} value={f.providerNpi} onChange={set("providerNpi")} maxLength={10} /></Field>
          <Field label="Rate type *"><select className={input} value={f.rateType} onChange={set("rateType")}>{RATE_TYPES.map(([k, l]) => <option key={k} value={k}>{l}</option>)}</select></Field>
          {f.rateType === "fixed" && <Field label="Contracted amount ($) *"><input className={input} inputMode="decimal" value={f.amount} onChange={set("amount")} /></Field>}
          {f.rateType === "pct_medicare" && <Field label="Medicare amount ($) *"><input className={input} inputMode="decimal" value={f.medicareAmount} onChange={set("medicareAmount")} /></Field>}
          {f.rateType !== "fixed" && <Field label="Percent *" hint={f.rateType === "pct_billed" ? "Of the billed charge for the line." : "Of the Medicare amount."}><input className={input} inputMode="decimal" value={f.percent} onChange={set("percent")} /></Field>}
          {f.rateType !== "pct_billed" && <Field label="Units"><select className={input} value={f.unitBasis} onChange={set("unitBasis")}>{UNIT_BASIS.map(([k, l]) => <option key={k} value={k}>{l}</option>)}</select></Field>}
          <Field label="Effective start *"><input type="date" className={input} value={f.effectiveStart} onChange={set("effectiveStart")} /></Field>
          <Field label="Effective end" hint="Blank = no end date."><input type="date" className={input} value={f.effectiveEnd} onChange={set("effectiveEnd")} /></Field>
          <Field label="Contract reference"><input className={input} value={f.contractRef} onChange={set("contractRef")} /></Field>
          <label className="flex items-center gap-2 text-sm text-slate-700 mt-6"><input type="checkbox" checked={f.active} onChange={set("active")} className="accent-teal-600" />Active</label>
        </div>
        <Field label="Notes"><textarea className={`${input} h-16`} value={f.notes} onChange={set("notes")} /></Field>
        {errors.length > 0 && <Notice tone="error">{errors.map((m, i) => <div key={i}>{m}</div>)}</Notice>}
        <div className="flex justify-end gap-2">
          <button type="button" className={plain} onClick={onClose}>Cancel</button>
          <button type="submit" className={primary} disabled={busy}>{busy ? "Saving…" : "Save rate"}</button>
        </div>
      </form>
    </Modal>
  );
}

function RatesTab({ insurers }) {
  const [filters, setFiltersState] = useState({ insuranceId: "", plan: "", cpt: "", status: "active", effectiveOn: "", q: "" });
  const [page, setPage] = useState(1);
  const setFilters = (f) => { setPage(1); setFiltersState(f); };
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [editing, setEditing] = useState(null);
  const [history, setHistory] = useState(null);
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const q = new URLSearchParams({ page, pageSize: 50, status: filters.status });
    if (filters.insuranceId) q.set("insuranceId", filters.insuranceId);
    if (filters.plan) q.set("plan", filters.plan);
    if (filters.cpt) q.set("cpt", filters.cpt);
    if (filters.effectiveOn) q.set("effectiveOn", filters.effectiveOn);
    if (filters.q) q.set("q", filters.q);
    api(`/api/contract-rates?${q}`).then((d) => { setData(d); setError(""); }).catch((e) => setError(e?.message || "Could not load the rates."));
  }, [filters, page, tick]);
  const plans = usePlans(filters.insuranceId);
  const set = (k) => (e) => setFilters({ ...filters, [k]: e.target.value });
  const canEdit = data?.canEdit;
  async function toggle(r) {
    const reason = r.active ? window.prompt(`Deactivate ${r.cpt} for ${r.insuranceName}${r.planName ? ` · ${r.planName}` : ""}? Optional note:`, "") : "";
    if (reason === null) return;
    try {
      await api(`/api/contract-rates/${encodeURIComponent(r.id)}`, { method: "PUT", body: { ...r, active: !r.active, notes: reason ? `${r.notes ? `${r.notes}\n` : ""}${reason}` : r.notes } });
      setTick((n) => n + 1);
    } catch (e) { setError(e?.message || "Could not change the rate."); }
  }
  const pages = data ? Math.max(1, Math.ceil(data.total / data.pageSize)) : 1;
  return (
    <div>
      <div className="grid grid-cols-2 md:grid-cols-6 gap-2 mb-3">
        <Field label="Payer"><PayerSelect value={filters.insuranceId} onChange={(v) => setFilters({ ...filters, insuranceId: v, plan: "" })} insurers={insurers} allLabel="All payers" /></Field>
        <Field label="Plan"><input className={input} list="crf-plans" value={filters.plan} onChange={set("plan")} placeholder="Any" /><datalist id="crf-plans">{plans.map((p) => <option key={p} value={p} />)}</datalist></Field>
        <Field label="CPT"><input className={input} value={filters.cpt} onChange={set("cpt")} /></Field>
        <Field label="Effective on"><input type="date" className={input} value={filters.effectiveOn} onChange={set("effectiveOn")} /></Field>
        <Field label="Status"><select className={input} value={filters.status} onChange={set("status")}><option value="active">Active</option><option value="inactive">Inactive</option><option value="all">All</option></select></Field>
        <Field label="Search"><input className={input} value={filters.q} onChange={set("q")} placeholder="CPT, plan, note, contract" /></Field>
      </div>
      <div className="flex items-center justify-between mb-2">
        <span className="text-xs text-slate-500">{data ? `${data.total} rate${data.total === 1 ? "" : "s"}` : ""}{data && !canEdit ? " · read only" : ""}</span>
        {canEdit && <button className={primary} onClick={() => setEditing({})}><Plus size={14} className="inline mr-1" />Add rate</button>}
      </div>
      {error && <div className="mb-2"><Notice tone="error">{error}</Notice></div>}
      <div className="bg-white border border-slate-200 rounded-xl overflow-x-auto">
        <table className="w-full text-xs">
          <thead><tr className="text-left text-slate-500 border-b border-slate-200 bg-slate-50">
            <th className="px-2 py-2">Payer</th><th className="px-2">Plan</th><th className="px-2">CPT</th><th className="px-2">Mod</th><th className="px-2">POS</th><th className="px-2">NPI</th>
            <th className="px-2">Rate</th><th className="px-2">Effective</th><th className="px-2">Contract</th><th className="px-2">Status</th><th className="px-2">Updated</th><th className="px-2"></th>
          </tr></thead>
          <tbody>
            {(data?.rows || []).map((r) => (
              <tr key={r.id} className={`border-b border-slate-100 ${r.active ? "" : "text-slate-400"}`}>
                <td className="px-2 py-1.5">{r.insuranceName}{r.isDemo && <span className="ml-1 text-[10px] text-amber-700">DEMO</span>}</td>
                <td className="px-2">{r.planName || <span className="text-slate-400">all plans</span>}</td>
                <td className="px-2 font-medium">{r.cpt}</td><td className="px-2">{r.modifier}</td><td className="px-2">{r.pos}</td><td className="px-2">{r.providerNpi}</td>
                <td className="px-2">{r.summary}</td>
                <td className="px-2 whitespace-nowrap">{r.effectiveStart} → {r.effectiveEnd || "open"}</td>
                <td className="px-2">{r.contractRef}</td>
                <td className="px-2">{r.active ? "Active" : "Inactive"}</td>
                <td className="px-2 whitespace-nowrap">{String(r.updatedAt).slice(0, 10)} {r.updatedBy}</td>
                <td className="px-2 whitespace-nowrap text-right">
                  <button className="text-slate-500 hover:text-slate-800 mr-2" onClick={() => setHistory({ entity: "rate", id: r.id, title: `${r.cpt} · ${r.insuranceName}` })}>History</button>
                  {canEdit && <>
                    <button className="text-teal-700 hover:underline mr-2" onClick={() => setEditing(r)}><Pencil size={12} className="inline" /> Edit</button>
                    <button className="text-slate-600 hover:underline" onClick={() => toggle(r)}>{r.active ? "Deactivate" : "Reactivate"}</button>
                  </>}
                </td>
              </tr>
            ))}
            {data && !data.rows.length && <tr><td colSpan={12} className="px-3 py-6 text-center text-slate-400">No contracted rates match.</td></tr>}
          </tbody>
        </table>
      </div>
      {data && pages > 1 && (
        <div className="flex justify-end items-center gap-2 mt-2 text-xs text-slate-500">
          <button className={plain} disabled={page <= 1} onClick={() => setPage(page - 1)}>Previous</button>
          <span>Page {page} of {pages}</span>
          <button className={plain} disabled={page >= pages} onClick={() => setPage(page + 1)}>Next</button>
        </div>
      )}
      {editing && <RateForm rate={editing.id ? editing : null} insurers={insurers} onClose={() => setEditing(null)} onSaved={() => { setEditing(null); setTick((n) => n + 1); }} />}
      {history && <HistoryModal {...history} onClose={() => setHistory(null)} />}
    </div>
  );
}

// ---------- bundles ----------

const blankBundle = { name: "", insuranceId: "", planName: "", providerNpi: "", pos: "", amount: "", effectiveStart: "", effectiveEnd: "", active: true, notes: "", contractRef: "",
  items: [{ cpt: "", modifier: "", required: true, minUnits: "", maxUnits: "" }, { cpt: "", modifier: "", required: true, minUnits: "", maxUnits: "" }] };

function BundleForm({ bundle, insurers, onClose, onSaved }) {
  const [f, setF] = useState(() => (bundle ? {
    ...blankBundle, ...bundle,
    items: (bundle.items || []).map((i) => ({ cpt: i.cpt, modifier: i.modifier || "", required: i.required,
      minUnits: i.minUnitsX100 ? String(i.minUnitsX100 / 100) : "", maxUnits: i.maxUnitsX100 ? String(i.maxUnitsX100 / 100) : "" })),
  } : blankBundle));
  const [errors, setErrors] = useState([]);
  const [busy, setBusy] = useState(false);
  const plans = usePlans(f.insuranceId);
  const set = (k) => (e) => setF({ ...f, [k]: e.target.type === "checkbox" ? e.target.checked : e.target.value });
  const setItem = (i, k, v) => setF({ ...f, items: f.items.map((it, j) => (j === i ? { ...it, [k]: v } : it)) });
  async function save(e) {
    e.preventDefault();
    setBusy(true); setErrors([]);
    try {
      const body = { ...f, items: f.items.filter((i) => i.cpt.trim()) };
      await api(bundle ? `/api/contract-bundles/${encodeURIComponent(bundle.id)}` : "/api/contract-bundles", { method: bundle ? "PUT" : "POST", body });
      onSaved();
    } catch (err) { setErrors(err?.body?.errors || [err?.message || "Could not save."]); }
    setBusy(false);
  }
  return (
    <Modal title={bundle ? `Edit bundle ${bundle.name}` : "Add bundle rate"} onClose={onClose} wide>
      <form onSubmit={save} className="space-y-3">
        <div className="grid grid-cols-2 md:grid-cols-4 gap-3">
          <Field label="Bundle name *" className="md:col-span-2"><input className={input} value={f.name} onChange={set("name")} /></Field>
          <Field label="Payer *"><PayerSelect value={f.insuranceId} onChange={(v) => setF({ ...f, insuranceId: v })} insurers={insurers} /></Field>
          <Field label="Plan" hint="Blank = every plan."><input className={input} list="cb-plans" value={f.planName} onChange={set("planName")} /><datalist id="cb-plans">{plans.map((p) => <option key={p} value={p} />)}</datalist></Field>
          <Field label="Bundle amount ($) *"><input className={input} inputMode="decimal" value={f.amount} onChange={set("amount")} /></Field>
          <Field label="Effective start *"><input type="date" className={input} value={f.effectiveStart} onChange={set("effectiveStart")} /></Field>
          <Field label="Effective end"><input type="date" className={input} value={f.effectiveEnd} onChange={set("effectiveEnd")} /></Field>
          <Field label="Place of service" hint="Blank = any."><input className={input} value={f.pos} onChange={set("pos")} maxLength={2} /></Field>
          <Field label="Provider NPI" hint="Blank = every provider."><input className={input} value={f.providerNpi} onChange={set("providerNpi")} maxLength={10} /></Field>
          <Field label="Contract reference"><input className={input} value={f.contractRef} onChange={set("contractRef")} /></Field>
          <label className="flex items-center gap-2 text-sm text-slate-700 mt-6"><input type="checkbox" checked={f.active} onChange={set("active")} className="accent-teal-600" />Active</label>
        </div>
        <div>
          <div className="text-xs font-medium text-slate-600 mb-1">Included codes *</div>
          <p className="text-[11px] text-slate-400 mb-1">The bundle applies only when every required code is billed on the same claim for the same patient, date of service and provider. Optional codes are paid inside the bundle when present.</p>
          <table className="w-full text-xs">
            <thead><tr className="text-left text-slate-500"><th>CPT</th><th>Modifier</th><th>Required</th><th>Min units</th><th>Max units</th><th></th></tr></thead>
            <tbody>
              {f.items.map((it, i) => (
                <tr key={i}>
                  <td className="pr-1 py-0.5"><input className={input} value={it.cpt} onChange={(e) => setItem(i, "cpt", e.target.value)} maxLength={5} /></td>
                  <td className="pr-1"><input className={input} value={it.modifier} onChange={(e) => setItem(i, "modifier", e.target.value)} maxLength={2} placeholder="any" /></td>
                  <td className="pr-1 text-center"><input type="checkbox" checked={it.required} onChange={(e) => setItem(i, "required", e.target.checked)} className="accent-teal-600" /></td>
                  <td className="pr-1"><input className={input} value={it.minUnits} onChange={(e) => setItem(i, "minUnits", e.target.value)} inputMode="decimal" /></td>
                  <td className="pr-1"><input className={input} value={it.maxUnits} onChange={(e) => setItem(i, "maxUnits", e.target.value)} inputMode="decimal" /></td>
                  <td><button type="button" className="text-slate-400 hover:text-rose-600" onClick={() => setF({ ...f, items: f.items.filter((_, j) => j !== i) })} aria-label="Remove code"><X size={14} /></button></td>
                </tr>
              ))}
            </tbody>
          </table>
          <button type="button" className={`${plain} mt-1`} onClick={() => setF({ ...f, items: [...f.items, { cpt: "", modifier: "", required: true, minUnits: "", maxUnits: "" }] })}>Add code</button>
        </div>
        <Field label="Notes"><textarea className={`${input} h-14`} value={f.notes} onChange={set("notes")} /></Field>
        {errors.length > 0 && <Notice tone="error">{errors.map((m, i) => <div key={i}>{m}</div>)}</Notice>}
        <div className="flex justify-end gap-2">
          <button type="button" className={plain} onClick={onClose}>Cancel</button>
          <button type="submit" className={primary} disabled={busy}>{busy ? "Saving…" : "Save bundle"}</button>
        </div>
      </form>
    </Modal>
  );
}

function BundlesTab({ insurers }) {
  const [insuranceId, setInsuranceId] = useState("");
  const [status, setStatus] = useState("active");
  const [data, setData] = useState(null);
  const [error, setError] = useState("");
  const [editing, setEditing] = useState(null);
  const [history, setHistory] = useState(null);
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const q = new URLSearchParams({ status });
    if (insuranceId) q.set("insuranceId", insuranceId);
    api(`/api/contract-bundles?${q}`).then((d) => { setData(d); setError(""); }).catch((e) => setError(e?.message || "Could not load bundles."));
  }, [insuranceId, status, tick]);
  return (
    <div>
      <div className="flex flex-wrap items-end gap-2 mb-3">
        <div className="w-64"><Field label="Payer"><PayerSelect value={insuranceId} onChange={setInsuranceId} insurers={insurers} allLabel="All payers" /></Field></div>
        <div className="w-40"><Field label="Status"><select className={input} value={status} onChange={(e) => setStatus(e.target.value)}><option value="active">Active</option><option value="inactive">Inactive</option><option value="all">All</option></select></Field></div>
        {data?.canEdit && <button className={`${primary} ml-auto`} onClick={() => setEditing({})}><Plus size={14} className="inline mr-1" />Add bundle</button>}
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      <div className="space-y-2">
        {(data?.rows || []).map((b) => (
          <div key={b.id} className={`bg-white border border-slate-200 rounded-xl p-3 ${b.active ? "" : "opacity-60"}`}>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <div className="font-medium text-slate-800">{b.name} · ${b.amount}{b.isDemo && <span className="ml-1 text-[10px] text-amber-700">DEMO</span>}</div>
                <div className="text-xs text-slate-500">{b.insuranceName}{b.planName ? ` · ${b.planName}` : " · all plans"} · {b.effectiveStart} → {b.effectiveEnd || "open"}{b.pos ? ` · POS ${b.pos}` : ""}{b.providerNpi ? ` · NPI ${b.providerNpi}` : ""} · {b.active ? "Active" : "Inactive"}</div>
              </div>
              <div className="text-xs">
                <button className="text-slate-500 hover:text-slate-800 mr-3" onClick={() => setHistory({ entity: "bundle", id: b.id, title: b.name })}>History</button>
                {data.canEdit && <button className="text-teal-700 hover:underline" onClick={() => setEditing(b)}>Edit</button>}
              </div>
            </div>
            <div className="flex flex-wrap gap-1 mt-2">
              {(b.items || []).map((i) => (
                <span key={`${i.cpt}-${i.modifier}`} className={`text-[11px] px-1.5 py-0.5 rounded border ${i.required ? "bg-sky-50 border-sky-200 text-sky-800" : "bg-slate-50 border-slate-200 text-slate-600"}`}>
                  {i.cpt}{i.modifier ? `-${i.modifier}` : ""}{i.required ? "" : " (optional)"}{i.minUnitsX100 ? ` min ${i.minUnitsX100 / 100}` : ""}{i.maxUnitsX100 ? ` max ${i.maxUnitsX100 / 100}` : ""}
                </span>
              ))}
            </div>
          </div>
        ))}
        {data && !data.rows.length && <p className="text-sm text-slate-400 py-6 text-center">No bundle rates.</p>}
      </div>
      {editing && <BundleForm bundle={editing.id ? editing : null} insurers={insurers} onClose={() => setEditing(null)} onSaved={() => { setEditing(null); setTick((n) => n + 1); }} />}
      {history && <HistoryModal {...history} onClose={() => setHistory(null)} />}
    </div>
  );
}

// ---------- import ----------

function ImportTab() {
  const [file, setFile] = useState(null);
  const [preview, setPreview] = useState(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [done, setDone] = useState(null);
  const [show, setShow] = useState("all");
  async function runPreview() {
    if (!file) return;
    setBusy(true); setError(""); setPreview(null); setDone(null);
    try { setPreview(await apiUpload("/api/contract-rates/import/preview", file)); } catch (e) { setError(e?.message || "Could not read the file."); }
    setBusy(false);
  }
  async function commit() {
    const valid = preview.rows.filter((r) => r.status === "valid");
    setBusy(true); setError("");
    try {
      const r = await api("/api/contract-rates/import/commit", { method: "POST", body: { fileName: file?.name || "", rows: valid.map((v) => ({ line: v.line, payer: v.payer, input: v.input })) } });
      setDone(r); setPreview(null); setFile(null);
    } catch (e) { setError(e?.message || "Nothing was imported."); }
    setBusy(false);
  }
  const counts = preview?.counts || {};
  const rows = (preview?.rows || []).filter((r) => show === "all" || r.status === show);
  return (
    <div className="space-y-3">
      <Notice>
        Upload a CSV or Excel (.xlsx) file. Required columns: Payer (or Payer ID), CPT, Rate Type, Amount (or Medicare Amount and Percent), Effective Start.
        Optional: Plan, Modifier, POS, Provider NPI, Unit Basis, Effective End, Active, Contract Ref, Notes. Nothing is saved until you confirm, and existing rates are never overwritten.
      </Notice>
      <div className="flex flex-wrap items-center gap-2">
        <input type="file" accept=".csv,.xlsx,text/csv,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" onChange={(e) => { setFile(e.target.files?.[0] || null); setPreview(null); setDone(null); }} className="text-sm" />
        <button className={primary} disabled={!file || busy} onClick={runPreview}>{busy && !preview ? <Loader2 size={14} className="inline animate-spin mr-1" /> : <Upload size={14} className="inline mr-1" />}Preview</button>
        <button className={plain} onClick={() => download("/api/contract-rates/import/template").catch((e) => setError(e?.message))}><Download size={14} className="inline mr-1" />Template</button>
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      {done && <Notice tone="ok">{done.created} rate{done.created === 1 ? "" : "s"} imported.{done.skipped?.length ? ` ${done.skipped.length} skipped because they changed since the preview: ${done.skipped.map((s) => `line ${s.line} (${(s.errors || []).join(" ") || s.status})`).join("; ")}.` : ""}</Notice>}
      {preview && (
        <div>
          <div className="flex flex-wrap items-center gap-2 mb-2 text-xs">
            {[["all", `All ${preview.rows.length}`], ["valid", `Valid ${counts.valid || 0}`], ["duplicate", `Duplicate ${counts.duplicate || 0}`], ["overlap", `Overlapping ${counts.overlap || 0}`], ["invalid", `Invalid ${counts.invalid || 0}`]].map(([k, l]) => (
              <button key={k} onClick={() => setShow(k)} className={`px-2 py-1 rounded border ${show === k ? "bg-slate-900 text-white border-slate-900" : "bg-white border-slate-200"}`}>{l}</button>
            ))}
            <span className="ml-auto" />
            <button className={plain} onClick={() => { setPreview(null); setFile(null); }}>Cancel import</button>
            <button className={primary} disabled={busy || !counts.valid} onClick={commit}>Import {counts.valid || 0} valid rate{counts.valid === 1 ? "" : "s"}</button>
          </div>
          <div className="bg-white border border-slate-200 rounded-xl overflow-x-auto max-h-[60vh]">
            <table className="w-full text-xs">
              <thead className="sticky top-0 bg-slate-50"><tr className="text-left text-slate-500 border-b"><th className="px-2 py-1.5">Line</th><th className="px-2">Result</th><th className="px-2">Payer</th><th className="px-2">Plan</th><th className="px-2">CPT</th><th className="px-2">Rate</th><th className="px-2">Effective</th><th className="px-2">Problem</th></tr></thead>
              <tbody>
                {rows.map((r) => (
                  <tr key={r.line} className="border-b border-slate-100">
                    <td className="px-2 py-1">{r.line}</td><td className="px-2"><Pill status={r.status} /></td><td className="px-2">{r.payer || r.input?.insuranceId}</td>
                    <td className="px-2">{r.input?.planName}</td><td className="px-2">{r.input?.cpt}{r.input?.modifier ? `-${r.input.modifier}` : ""}</td>
                    <td className="px-2">{r.summary}</td><td className="px-2 whitespace-nowrap">{r.input?.effectiveStart}{r.input?.effectiveEnd ? ` → ${r.input.effectiveEnd}` : ""}</td>
                    <td className="px-2 text-slate-600">{(r.errors || []).join(" ")}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  );
}

// ---------- copy ----------

function CopyTab({ insurers }) {
  const year = new Date().getFullYear();
  const [req, setReq] = useState({ fromInsuranceId: "", fromPlan: "", fromYear: String(year), toInsuranceId: "", toPlan: "", effectiveStart: `${year + 1}-01-01`, effectiveEnd: "", adjustPercent: "", endSource: false });
  const [preview, setPreview] = useState(null);
  const [exclude, setExclude] = useState({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [done, setDone] = useState(null);
  const fromPlans = usePlans(req.fromInsuranceId);
  const toPlans = usePlans(req.toInsuranceId);
  const set = (k) => (e) => { setReq({ ...req, [k]: e.target.type === "checkbox" ? e.target.checked : e.target.value }); setPreview(null); };
  const body = () => ({ ...req, fromYear: Number(req.fromYear) || 0, toInsuranceId: req.toInsuranceId || req.fromInsuranceId, exclude: Object.keys(exclude).filter((k) => exclude[k]) });
  async function run(kind) {
    setBusy(true); setError(""); if (kind === "preview") { setDone(null); }
    try {
      const r = await api(`/api/contract-rates/copy/${kind}`, { method: "POST", body: body() });
      if (kind === "preview") setPreview(r); else { setDone(r); setPreview(null); setExclude({}); }
    } catch (e) { setError(e?.message || "Could not copy."); }
    setBusy(false);
  }
  const counts = preview?.counts || {};
  const includedValid = (preview?.rows || []).filter((r) => r.status === "valid" && !exclude[r.sourceId]).length;
  return (
    <div className="space-y-3">
      <Notice>Copy one payer/plan's rates for a year into a new period (or another plan), optionally raising or lowering every dollar amount. Review the preview, untick any rate you do not want, then confirm.</Notice>
      <div className="grid grid-cols-2 md:grid-cols-4 gap-3">
        <Field label="From payer *"><PayerSelect value={req.fromInsuranceId} onChange={(v) => { setReq({ ...req, fromInsuranceId: v, fromPlan: "" }); setPreview(null); }} insurers={insurers} /></Field>
        <Field label="From plan" hint="Blank = rates that apply to all plans."><input className={input} list="cc-from" value={req.fromPlan} onChange={set("fromPlan")} /><datalist id="cc-from">{fromPlans.map((p) => <option key={p} value={p} />)}</datalist></Field>
        <Field label="From year *"><input className={input} value={req.fromYear} onChange={set("fromYear")} inputMode="numeric" /></Field>
        <Field label="Adjust amounts by %" hint="e.g. 3 or -2.5. Blank = no change."><input className={input} value={req.adjustPercent} onChange={set("adjustPercent")} inputMode="decimal" /></Field>
        <Field label="To payer" hint="Blank = same payer."><PayerSelect value={req.toInsuranceId} onChange={(v) => { setReq({ ...req, toInsuranceId: v }); setPreview(null); }} insurers={insurers} allLabel="Same payer" /></Field>
        <Field label="To plan"><input className={input} list="cc-to" value={req.toPlan} onChange={set("toPlan")} /><datalist id="cc-to">{toPlans.map((p) => <option key={p} value={p} />)}</datalist></Field>
        <Field label="New effective start *"><input type="date" className={input} value={req.effectiveStart} onChange={set("effectiveStart")} /></Field>
        <Field label="New effective end"><input type="date" className={input} value={req.effectiveEnd} onChange={set("effectiveEnd")} /></Field>
      </div>
      <label className="flex items-start gap-2 text-sm text-slate-700">
        <input type="checkbox" checked={req.endSource} onChange={set("endSource")} className="mt-1 accent-teal-600" />
        <span>End-date the current rates the day before the new start, when they would otherwise overlap (copying forward into the same plan). Each end date is recorded in the history.</span>
      </label>
      <div className="flex gap-2">
        <button className={primary} disabled={busy || !req.fromInsuranceId || !req.effectiveStart} onClick={() => run("preview")}><Copy size={14} className="inline mr-1" />Preview copy</button>
        {preview && <button className={primary} disabled={busy || includedValid === 0} onClick={() => run("commit")}>Create {includedValid} rate{includedValid === 1 ? "" : "s"}</button>}
        {preview && <button className={plain} onClick={() => setPreview(null)}>Cancel</button>}
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      {done && <Notice tone="ok">{done.created} rate{done.created === 1 ? "" : "s"} created.</Notice>}
      {preview && (
        <div className="bg-white border border-slate-200 rounded-xl overflow-x-auto max-h-[60vh]">
          <div className="px-3 py-2 text-xs text-slate-500">Valid {counts.valid || 0} · duplicate {counts.duplicate || 0} · overlapping {counts.overlap || 0} · invalid {counts.invalid || 0}</div>
          <table className="w-full text-xs">
            <thead className="sticky top-0 bg-slate-50"><tr className="text-left text-slate-500 border-b"><th className="px-2 py-1.5">Copy</th><th className="px-2">Result</th><th className="px-2">CPT</th><th className="px-2">Current rate</th><th className="px-2">New rate</th><th className="px-2">New dates</th><th className="px-2">Note</th></tr></thead>
            <tbody>
              {preview.rows.map((r) => (
                <tr key={r.sourceId} className="border-b border-slate-100">
                  <td className="px-2 py-1">{r.status === "valid" && <input type="checkbox" checked={!exclude[r.sourceId]} onChange={(e) => setExclude({ ...exclude, [r.sourceId]: !e.target.checked })} className="accent-teal-600" aria-label="Copy this rate" />}</td>
                  <td className="px-2"><Pill status={r.status} /></td>
                  <td className="px-2">{r.target?.cpt}{r.target?.modifier ? `-${r.target.modifier}` : ""}</td>
                  <td className="px-2">{r.source?.summary} <span className="text-slate-400">({r.source?.effectiveStart} → {r.source?.effectiveEnd || "open"})</span></td>
                  <td className="px-2 font-medium">{r.target?.summary}</td>
                  <td className="px-2 whitespace-nowrap">{r.target?.effectiveStart} → {r.target?.effectiveEnd || "open"}</td>
                  <td className="px-2 text-slate-600">{r.message}{r.endSourceOn ? ` Current rate will end ${r.endSourceOn}.` : ""}</td>
                </tr>
              ))}
              {!preview.rows.length && <tr><td colSpan={7} className="px-3 py-6 text-center text-slate-400">No rates found for that payer, plan and year.</td></tr>}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

// ---------- tolerance ----------

function ToleranceTab() {
  const [data, setData] = useState(null);
  const [f, setF] = useState({ toleranceAmount: "", tolerancePercent: "" });
  const [msg, setMsg] = useState(null);
  const [busy, setBusy] = useState(false);
  const load = useCallback(() => api("/api/contract-settings").then((d) => { setData(d); setF({ toleranceAmount: d.toleranceAmount, tolerancePercent: d.tolerancePercent }); }).catch((e) => setMsg({ ok: false, text: e?.message })), []);
  useEffect(() => { load(); }, [load]);
  async function save(e) {
    e.preventDefault();
    setBusy(true); setMsg(null);
    try { await api("/api/contract-settings", { method: "PUT", body: f }); setMsg({ ok: true, text: "Saved. New payment checks use this tolerance; earlier checks keep the tolerance they were calculated with." }); load(); }
    catch (err) { setMsg({ ok: false, text: err?.message || "Could not save." }); }
    setBusy(false);
  }
  if (!data) return msg ? <Notice tone="error">{msg.text}</Notice> : <Loader2 className="animate-spin text-slate-400" />;
  return (
    <form onSubmit={save} className="max-w-xl space-y-3">
      <Notice>A payment counts as paid correctly when the payer's allowed amount is within this tolerance of the contracted amount. When both are set, the larger one applies to each line.</Notice>
      <div className="grid grid-cols-2 gap-3">
        <Field label="Tolerance amount ($)" hint="Default $0.01."><input className={input} value={f.toleranceAmount} onChange={(e) => setF({ ...f, toleranceAmount: e.target.value })} disabled={!data.canEdit} inputMode="decimal" /></Field>
        <Field label="Tolerance percent (%)" hint="Of the expected amount. 0 = off."><input className={input} value={f.tolerancePercent} onChange={(e) => setF({ ...f, tolerancePercent: e.target.value })} disabled={!data.canEdit} inputMode="decimal" /></Field>
      </div>
      {data.updatedBy && <p className="text-xs text-slate-400">Last changed {String(data.updatedAt).slice(0, 16).replace("T", " ")} by {data.updatedBy}.</p>}
      {msg && <Notice tone={msg.ok ? "ok" : "error"}>{msg.text}</Notice>}
      {data.canEdit && <button type="submit" className={primary} disabled={busy}>Save tolerance</button>}
    </form>
  );
}

// ---------- history ----------

function describeChange(oldV, newV) {
  if (!oldV || !newV) return null;
  const keys = [...new Set([...Object.keys(oldV), ...Object.keys(newV)])].filter((k) => JSON.stringify(oldV[k]) !== JSON.stringify(newV[k]));
  return keys.map((k) => `${k}: ${oldV[k] === undefined || oldV[k] === "" ? "—" : JSON.stringify(oldV[k])} → ${newV[k] === undefined || newV[k] === "" ? "—" : JSON.stringify(newV[k])}`);
}

function HistoryList({ entity, id }) {
  const [rows, setRows] = useState(null);
  const [error, setError] = useState("");
  useEffect(() => {
    const q = new URLSearchParams({ entity });
    if (id) q.set("id", id);
    api(`/api/contract-audit?${q}`).then((r) => setRows(r.rows || [])).catch((e) => setError(e?.message || "Could not load history."));
  }, [entity, id]);
  if (error) return <Notice tone="error">{error}</Notice>;
  if (!rows) return <Loader2 className="animate-spin text-slate-400" />;
  if (!rows.length) return <p className="text-sm text-slate-400">No changes recorded.</p>;
  return (
    <ul className="space-y-2 text-xs">
      {rows.map((r) => {
        const diff = describeChange(r.oldValue, r.newValue);
        return (
          <li key={r.id} className="border-l-2 border-slate-200 pl-2">
            <div className="text-slate-400">{String(r.changedAt).slice(0, 16).replace("T", " ")} · {r.changedBy} · {r.entity}{!id && r.entityId ? ` ${r.entityId}` : ""}</div>
            <div className="text-slate-700 font-medium">{r.action}</div>
            {diff ? diff.map((d, i) => <div key={i} className="text-slate-600 break-all">{d}</div>)
              : <div className="text-slate-500 break-all">{JSON.stringify(r.newValue || r.oldValue)}</div>}
          </li>
        );
      })}
    </ul>
  );
}

function HistoryModal({ entity, id, title, onClose }) {
  return <Modal title={`History · ${title}`} onClose={onClose}><HistoryList entity={entity} id={id} /></Modal>;
}

function HistoryTab() {
  const [entity, setEntity] = useState("rate");
  return (
    <div>
      <div className="flex gap-1 mb-3">
        {[["rate", "Rates"], ["bundle", "Bundles"], ["settings", "Tolerance"], ["import", "Imports"], ["recalculation", "Recalculations"], ["export", "Exports"]].map(([k, l]) => (
          <button key={k} onClick={() => setEntity(k)} className={`px-2.5 py-1 text-xs rounded-md border ${entity === k ? "bg-slate-900 text-white border-slate-900" : "bg-white border-slate-200 text-slate-600"}`}>{l}</button>
        ))}
      </div>
      <HistoryList entity={entity} key={entity} />
    </div>
  );
}

// ---------- page ----------

export default function ContractRatesSettings({ insurances, isAdmin }) {
  const [tab, setTab] = useState("rates");
  const insurers = useMemo(() => (insurances || []).filter((i) => i && i.id).sort((a, b) => String(a.name).localeCompare(String(b.name))), [insurances]);
  const tabs = [["rates", "Rates"], ["bundles", "Bundles"], ...(isAdmin ? [["import", "Import"], ["copy", "Copy forward"]] : []), ["tolerance", "Tolerance"], ["history", "History"]];
  return (
    <div>
      <div className="mb-4">
        <h2 className="text-lg font-semibold text-slate-800">Contracted rates</h2>
        <p className="text-sm text-slate-500">The amounts each payer and plan agreed to allow. Payments are checked against these when they are posted, and differences appear in Reports → Contract variance.</p>
      </div>
      <div className="flex flex-wrap gap-1 mb-4 border-b border-slate-200">
        {tabs.map(([k, l]) => (
          <button key={k} onClick={() => setTab(k)} className={`px-3 py-2 text-sm -mb-px border-b-2 ${tab === k ? "border-teal-600 text-teal-700 font-medium" : "border-transparent text-slate-500 hover:text-slate-700"}`}>{l}</button>
        ))}
      </div>
      {tab === "rates" && <RatesTab insurers={insurers} />}
      {tab === "bundles" && <BundlesTab insurers={insurers} />}
      {tab === "import" && <ImportTab />}
      {tab === "copy" && <CopyTab insurers={insurers} />}
      {tab === "tolerance" && <ToleranceTab />}
      {tab === "history" && <HistoryTab />}
    </div>
  );
}
