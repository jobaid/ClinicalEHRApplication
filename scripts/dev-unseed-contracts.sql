-- Removes everything scripts/dev-seed-contracts.sql created, and the payment checks, follow-up
-- history, transactions and audit rows made while trying it. Safe to run more than once.
--
-- Matches only ids beginning DEMO- (and rows flagged is_demo), so it cannot touch a real patient,
-- payer, rate or payment.

\echo 'Removing DEMO contracted-rate data.'

BEGIN;

DELETE FROM claim_line_variance_events
 WHERE variance_id IN (SELECT id FROM claim_line_variances WHERE is_demo OR patient_id LIKE 'DEMO-%');
DELETE FROM claim_line_variances WHERE is_demo OR patient_id LIKE 'DEMO-%';

DELETE FROM contract_audit
 WHERE entity_id LIKE 'DEMO-%'
    OR (entity IN ('rate', 'bundle') AND entity_id IN (SELECT id FROM contract_rates WHERE is_demo
                                                       UNION SELECT id FROM contract_bundles WHERE is_demo));
DELETE FROM contract_bundle_items WHERE bundle_id IN (SELECT id FROM contract_bundles WHERE is_demo OR id LIKE 'DEMO-%');
DELETE FROM contract_bundles WHERE is_demo OR id LIKE 'DEMO-%';
DELETE FROM contract_rates   WHERE is_demo OR id LIKE 'DEMO-%';

DELETE FROM transactions       WHERE patient_id = 'DEMO-PAT-1' OR charge_id LIKE 'DEMO-CHG-%';
DELETE FROM claims             WHERE id LIKE 'DEMO-CLM-%';
DELETE FROM charges            WHERE id LIKE 'DEMO-CHG-%';
DELETE FROM insurance_policies WHERE id LIKE 'DEMO-POL-%';
DELETE FROM patients           WHERE id LIKE 'DEMO-PAT-%';
DELETE FROM insurance          WHERE id LIKE 'DEMO-INS-%';

COMMIT;
