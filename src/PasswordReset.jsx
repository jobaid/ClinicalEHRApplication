// "Forgot password?" on the login page, and the screen an emailed reset link opens.

import { useEffect, useState } from "react";
import { forgotPasswordStatus, requestPasswordReset, resetPasswordWithToken } from "./firebase/authService";
import { MIN_PASSWORD, passwordProblem } from "./passwordRules";

const input = "w-full border border-slate-200 rounded-lg px-3.5 py-2.5 text-sm bg-slate-50/60 focus:bg-white focus:outline-none focus:ring-2 focus:ring-teal-500/40 focus:border-teal-500";
const primary = "w-full bg-teal-600 text-white text-sm font-semibold py-2.5 rounded-lg hover:bg-teal-700 disabled:opacity-60";

function Shell({ title, children }) {
  return (
    <div className="min-h-screen bg-slate-50 flex items-center justify-center p-4 font-sans">
      <div className="w-full max-w-sm bg-white rounded-2xl shadow-xl border border-slate-200 p-7">
        <h1 className="text-xl font-bold text-slate-900 mb-2">{title}</h1>
        {children}
      </div>
    </div>
  );
}

const BackLink = ({ onClick }) => (
  <button type="button" onClick={onClick} className="w-full mt-3 text-slate-500 text-sm hover:underline">Back to sign in</button>
);

const ErrorText = ({ children }) => children
  ? <p role="alert" className="text-rose-700 bg-rose-50 border border-rose-200 rounded-lg px-3 py-2 text-xs first-letter:uppercase">{children}</p>
  : null;

export function ForgotPasswordScreen({ initialEmail, onBack }) {
  const [enabled, setEnabled] = useState(null);
  const [email, setEmail] = useState(initialEmail || "");
  const [busy, setBusy] = useState(false);
  const [sent, setSent] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let live = true;
    // If the check itself fails, show the form: submitting it will report the real problem.
    forgotPasswordStatus().then((ok) => live && setEnabled(ok)).catch(() => live && setEnabled(true));
    return () => { live = false; };
  }, []);

  async function submit(e) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await requestPasswordReset(email.trim());
      setSent(true);
    } catch (err) {
      setError(err?.message || "That did not work. Please try again.");
    }
    setBusy(false);
  }

  if (sent) {
    return (
      <Shell title="Request sent">
        <p className="text-sm text-slate-600">
          If <span className="font-medium">{email.trim()}</span> has an account, a reset link is on its way.
          It works once and expires in 30 minutes.
        </p>
        <p className="text-sm text-slate-600 mt-3">
          <span className="font-medium">Staff:</span> the link goes to your administrator. Let them know you asked.<br />
          <span className="font-medium">Administrators:</span> it goes to your own email. Check the spam folder too.
        </p>
        <BackLink onClick={onBack} />
      </Shell>
    );
  }
  if (enabled === false) {
    return (
      <Shell title="Forgot your password?">
        <p className="text-sm text-slate-600">
          Password reset by email is not set up here yet. Ask your administrator to set a new password for you.
        </p>
        <BackLink onClick={onBack} />
      </Shell>
    );
  }
  return (
    <Shell title="Forgot your password?">
      <p className="text-sm text-slate-500 mb-4">Enter the email address you sign in with. Reset links for staff are sent to the administrator.</p>
      <form onSubmit={submit} className="space-y-3">
        <input type="email" required autoFocus autoComplete="username" aria-label="Email address" placeholder="you@example.com"
          className={input} value={email} onChange={(e) => setEmail(e.target.value)} />
        <ErrorText>{error}</ErrorText>
        <button type="submit" disabled={busy || enabled === null} className={primary}>{busy ? "Sending…" : "Send reset link"}</button>
      </form>
      <BackLink onClick={onBack} />
    </Shell>
  );
}

export function ResetPasswordScreen({ token, onDone }) {
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(""); // the account whose password was set
  const [error, setError] = useState("");

  async function submit(e) {
    e.preventDefault();
    const problem = passwordProblem(password) || (password !== confirm ? "The two passwords don't match." : "");
    if (problem) { setError(problem); return; }
    setBusy(true);
    setError("");
    try {
      setDone(await resetPasswordWithToken(token, password));
    } catch (err) {
      setError(err?.message || "That did not work. Please try again.");
    }
    setBusy(false);
  }

  if (done) {
    return (
      <Shell title="Password changed">
        <p className="text-sm text-slate-600 mb-4">
          <span className="font-medium">{done}</span> can now sign in with the new password, and has been signed out on every device.
        </p>
        <button onClick={onDone} className={primary}>Continue</button>
      </Shell>
    );
  }
  return (
    <Shell title="Choose a new password">
      <form onSubmit={submit} className="space-y-3">
        <input type="password" required autoFocus autoComplete="new-password" aria-label="New password"
          placeholder={`New password (at least ${MIN_PASSWORD} characters)`}
          className={input} value={password} onChange={(e) => setPassword(e.target.value)} />
        <input type="password" required autoComplete="new-password" aria-label="Confirm new password" placeholder="Confirm new password"
          className={input} value={confirm} onChange={(e) => setConfirm(e.target.value)} />
        <ErrorText>{error}</ErrorText>
        <button type="submit" disabled={busy} className={primary}>{busy ? "Saving…" : "Set new password"}</button>
      </form>
      <BackLink onClick={onDone} />
    </Shell>
  );
}
