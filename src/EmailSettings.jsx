// Settings → Email: the practice's outgoing mail account, and each person's own.
//
// The server never returns a saved password, only whether there is one. Leaving the password box
// empty keeps the saved one, as long as the server and username are unchanged.

import { useEffect, useState } from "react";
import { api } from "./firebase/apiClient";
import { changeOwnEmail } from "./firebase/authService";

const input = "w-full border border-slate-300 rounded-lg px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-teal-500 focus:border-teal-500";
const primary = "text-sm rounded-lg px-4 py-2 bg-teal-600 text-white font-medium hover:bg-teal-700 disabled:opacity-50";
const plain = "text-sm rounded-lg px-3 py-2 border border-slate-200 text-slate-700 hover:bg-slate-50 disabled:opacity-50";

const PRESETS = [
  { label: "Gmail / Google Workspace", host: "smtp.gmail.com", port: 587, security: "starttls" },
  { label: "Microsoft 365", host: "smtp.office365.com", port: 587, security: "starttls" },
  { label: "Outlook.com", host: "smtp-mail.outlook.com", port: 587, security: "starttls" },
  { label: "Yahoo", host: "smtp.mail.yahoo.com", port: 465, security: "tls" },
  { label: "Zoho", host: "smtp.zoho.com", port: 465, security: "tls" },
];

const EMPTY = { host: "", port: 587, security: "starttls", username: "", password: "", fromEmail: "", fromName: "", currentPassword: "" };

const formFrom = (a) => a.configured
  ? { ...EMPTY, host: a.host, port: a.port, security: a.security, username: a.username, fromEmail: a.fromEmail, fromName: a.fromName }
  : EMPTY;

function Field({ label, hint, children }) {
  return (
    <label className="block">
      <span className="block text-xs font-medium text-slate-500 mb-1">{label}</span>
      {children}
      {hint && <span className="block text-[11px] text-slate-400 mt-1">{hint}</span>}
    </label>
  );
}

function Notice({ message }) {
  if (!message) return null;
  const tone = message.ok ? "text-emerald-700 bg-emerald-50 border-emerald-200" : "text-rose-700 bg-rose-50 border-rose-200";
  return <p role={message.ok ? "status" : "alert"} className={`text-xs border rounded-lg px-3 py-2 first-letter:uppercase ${tone}`}>{message.text}</p>;
}

/** One mail account. `base` is the endpoint; `practice` adds the admin-only parts. */
function MailAccount({ base, practice, account, onChange }) {
  const [form, setForm] = useState(() => formFrom(account));
  const [testTo, setTestTo] = useState("");
  const [busy, setBusy] = useState("");
  const [message, setMessage] = useState(null);
  const set = (k) => (e) => setForm((f) => ({ ...f, [k]: e.target.value }));

  async function run(name, work, success) {
    setBusy(name);
    setMessage(null);
    try {
      await work();
      setMessage({ ok: true, text: success });
    } catch (err) {
      setMessage({ ok: false, text: err?.message || "That did not work. Please try again." });
    }
    setBusy("");
  }

  const save = (e) => {
    e.preventDefault();
    run("save", async () => {
      const next = await api(base, { method: "PUT", body: { ...form, port: Number(form.port) } });
      setForm(formFrom(next));
      onChange(next);
    }, "Saved. Send a test message to check that it works.");
  };

  const remove = () => run("remove", async () => {
    const next = await api(base, { method: "DELETE" });
    setForm(formFrom(next));
    onChange(next);
  }, "Removed.");

  const test = () => run("test", () => api(`${base}/test`, { method: "POST", body: { to: testTo.trim() } }),
    `Test message sent to ${testTo.trim()}.`);

  function choosePreset(e) {
    const p = PRESETS.find((x) => x.label === e.target.value);
    if (p) setForm((f) => ({ ...f, host: p.host, port: p.port, security: p.security }));
  }

  return (
    <div className="space-y-3">
      <form onSubmit={save} className="grid sm:grid-cols-2 gap-3">
        <Field label="Email provider">
          <select className={input} value={PRESETS.find((p) => p.host === form.host)?.label || ""} onChange={choosePreset}>
            <option value="">Other</option>
            {PRESETS.map((p) => <option key={p.label}>{p.label}</option>)}
          </select>
        </Field>
        <Field label="Mail server (SMTP)">
          <input className={input} required value={form.host} onChange={set("host")} placeholder="smtp.example.com" />
        </Field>
        <Field label="Encryption">
          <select className={input} value={form.security}
            onChange={(e) => setForm((f) => ({ ...f, security: e.target.value, port: e.target.value === "tls" ? 465 : 587 }))}>
            <option value="starttls">STARTTLS (port 587)</option>
            <option value="tls">SSL/TLS (port 465)</option>
          </select>
        </Field>
        <Field label="Port">
          <input className={input} type="number" min="1" max="65535" required value={form.port} onChange={set("port")} />
        </Field>
        <Field label="Username" hint="Usually the full email address.">
          <input className={input} autoComplete="off" value={form.username} onChange={set("username")} />
        </Field>
        <Field label="Email password" hint={account.hasPassword ? "Saved. Leave empty to keep it." : "Gmail, Yahoo and others need an app password, not your normal one."}>
          <input className={input} type="password" autoComplete="new-password" value={form.password} onChange={set("password")}
            placeholder={account.hasPassword ? "••••••••" : ""} />
        </Field>
        <Field label="Sender address">
          <input className={input} type="email" required value={form.fromEmail} onChange={set("fromEmail")} placeholder="office@example.com" />
        </Field>
        <Field label="Sender name">
          <input className={input} maxLength={100} value={form.fromName} onChange={set("fromName")} />
        </Field>
        {practice && (
          <Field label="Your CuraNex password" hint="Needed to save changes to the practice account.">
            <input className={input} type="password" required autoComplete="current-password" value={form.currentPassword} onChange={set("currentPassword")} />
          </Field>
        )}
        <div className="sm:col-span-2 flex gap-2">
          <button type="submit" disabled={!!busy} className={primary}>{busy === "save" ? "Saving…" : "Save"}</button>
          {account.configured && (
            <button type="button" onClick={remove} disabled={!!busy} className={`${plain} text-rose-600`}>
              {busy === "remove" ? "Removing…" : "Remove"}
            </button>
          )}
        </div>
      </form>

      {(account.configured || (practice && account.practiceFrom)) && (
        <div className="flex flex-wrap items-end gap-2 border-t border-slate-100 pt-3">
          <div className="flex-1 min-w-48">
            <Field label="Send a test message to">
              <input className={input} type="email" value={testTo} onChange={(e) => setTestTo(e.target.value)} placeholder="you@example.com" />
            </Field>
          </div>
          <button type="button" onClick={test} disabled={!!busy || !testTo.trim()} className={plain}>
            {busy === "test" ? "Sending…" : "Send test"}
          </button>
        </div>
      )}
      <Notice message={message} />
    </div>
  );
}

function useAccount(path, skip) {
  const [account, setAccount] = useState(null);
  const [error, setError] = useState("");
  useEffect(() => {
    if (skip) return undefined;
    let live = true;
    api(path).then((a) => live && setAccount(a)).catch((e) => live && setError(e?.message || "Could not load the email settings."));
    return () => { live = false; };
  }, [path, skip]);
  return [account, setAccount, error];
}

const Section = ({ title, intro, children }) => (
  <section className="border border-slate-200 rounded-xl p-4">
    <h3 className="text-sm font-semibold text-slate-800">{title}</h3>
    <p className="text-xs text-slate-500 mt-0.5 mb-4">{intro}</p>
    {children}
  </section>
);

const Loading = ({ error }) => <p className={`text-sm ${error ? "text-rose-600" : "text-slate-400"}`}>{error || "Loading…"}</p>;

function AdminEmail({ email, onChanged }) {
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState(null);

  async function submit(e) {
    e.preventDefault();
    if (next.trim().toLowerCase() !== confirm.trim().toLowerCase()) {
      setMessage({ ok: false, text: "The two email addresses don't match." });
      return;
    }
    setBusy(true);
    setMessage(null);
    try {
      const saved = await changeOwnEmail(password, next.trim());
      setNext(""); setConfirm(""); setPassword("");
      onChanged(saved);
      setMessage({ ok: true, text: `Saved. Sign in with ${saved} from now on.` });
    } catch (err) {
      setMessage({ ok: false, text: err?.message || "That did not work. Please try again." });
    }
    setBusy(false);
  }

  return (
    <form onSubmit={submit} className="space-y-3">
      <p className="text-sm text-slate-700">Current address: <span className="font-medium">{email}</span></p>
      <div className="grid sm:grid-cols-2 gap-3">
        <Field label="New email address" hint="Use a mailbox you can open.">
          <input className={input} type="email" required autoComplete="off" value={next} onChange={(e) => setNext(e.target.value)} />
        </Field>
        <Field label="New email address again">
          <input className={input} type="email" required autoComplete="off" value={confirm} onChange={(e) => setConfirm(e.target.value)} />
        </Field>
        <Field label="Confirm with your CuraNex password">
          <input className={input} type="password" required autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} />
        </Field>
      </div>
      <button type="submit" disabled={busy} className={primary}>{busy ? "Saving…" : "Change admin email"}</button>
      <Notice message={message} />
    </form>
  );
}

export default function EmailSettings({ isAdmin, email, onEmailChanged }) {
  const [practice, setPractice, practiceError] = useAccount("/api/admin/mail", !isAdmin);
  const [mine, setMine, mineError] = useAccount("/api/me/mail", false);
  const [policyError, setPolicyError] = useState("");

  async function setPolicy(allowUserMail) {
    setPolicyError("");
    try {
      setPractice(await api("/api/admin/mail/policy", { method: "PUT", body: { allowUserMail } }));
      setMine((m) => m && { ...m, allowUserMail });
    } catch (e) {
      setPolicyError(e?.message || "Could not save that setting.");
    }
  }

  return (
    <div className="space-y-4">
      {isAdmin && (
        <Section title="Admin email"
          intro="The address you sign in with. Password reset links are sent here: your own, and those of all staff. If there are several Super Admins, each of them receives the staff links.">
          <AdminEmail email={email} onChanged={onEmailChanged} />
        </Section>
      )}
      {isAdmin && (
        <Section title="Practice email account"
          intro="Sends password reset links, and any email from staff who have not set up their own account.">
          {!practice ? <Loading error={practiceError} /> : (
            <>
              {!practice.configured && practice.practiceFrom && (
                <p className="text-xs text-slate-600 bg-slate-50 border border-slate-200 rounded-lg px-3 py-2 mb-3">
                  Currently sending as {practice.practiceFrom}, from the server configuration. Saving an account here replaces it.
                </p>
              )}
              <MailAccount base="/api/admin/mail" practice account={practice} onChange={setPractice} />
              <label className="flex items-start gap-2 text-sm text-slate-700 border-t border-slate-100 mt-4 pt-3">
                <input type="checkbox" className="mt-0.5 accent-teal-600" checked={practice.allowUserMail} onChange={(e) => setPolicy(e.target.checked)} />
                <span>
                  Let staff send from their own email accounts
                  <span className="block text-xs text-slate-500">
                    Staff with permission can email patient records. Allow this only for email services your practice has approved for patient information.
                  </span>
                </span>
              </label>
              {policyError && <p className="text-xs text-rose-600 mt-2 first-letter:uppercase">{policyError}</p>}
            </>
          )}
        </Section>
      )}

      <Section title="My email account" intro="Optional. Email you send from the app goes out from this address instead of the practice one.">
        {!mine ? <Loading error={mineError} /> : mine.allowUserMail ? (
          <MailAccount base="/api/me/mail" account={mine} onChange={setMine} />
        ) : (
          <p className="text-sm text-slate-500">
            Your practice does not allow personal email accounts{mine.practiceFrom ? `. Email you send goes out from ${mine.practiceFrom}` : ""}.
          </p>
        )}
      </Section>
    </div>
  );
}
