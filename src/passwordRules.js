// The rule for new passwords, so every form says the same thing. The server enforces it as well:
// see checkNewPassword in server/throttle.go.
export const MIN_PASSWORD = 12;

/** What is wrong with a new password, or "" when it is acceptable. */
export function passwordProblem(password) {
  return password.length < MIN_PASSWORD ? `Password must be at least ${MIN_PASSWORD} characters.` : "";
}
