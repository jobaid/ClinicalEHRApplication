// Small helpers shared by the manual check posting screen (CheckPosting.jsx) and the patient
// ledger in app.jsx. Kept out of the .jsx files so those export components only.

/** Fired to open a check posting from anywhere (the ledger's "Check #" link). */
export const OPEN_CHECK_POSTING_EVENT = "open-check-posting";

export function openCheckPosting(id) {
  if (id) window.dispatchEvent(new CustomEvent(OPEN_CHECK_POSTING_EVENT, { detail: { id } }));
}

/** "UnitedHealthcare — UHC Medicare", or just the payer when there is no separate plan name. */
export function payerPlan(payer, plan) {
  const a = (payer || "").trim();
  const b = (plan || "").trim();
  if (!b || b.toLowerCase() === a.toLowerCase()) return a;
  if (!a) return b;
  return `${a} — ${b}`;
}

/** A ledger entry written by a manual check posting. */
export const isCheckPostingEntry = (p) => !!(p && p.checkPostingId);

/** Does a ledger entry match a "check # or insurance" search? */
export function postingMatches(p, q) {
  const t = (q || "").trim().toLowerCase();
  if (!t) return true;
  return [p.checkNumber, p.reference, p.insuranceName, p.planName, p.payer, p.checkPostingRef]
    .some((v) => typeof v === "string" && v.toLowerCase().includes(t));
}
