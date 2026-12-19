-- Filter actions use textual IDs rather than foreign keys. Keep the filter
-- and its other actions, removing only webhook references that no longer exist.
DELETE FROM filter_actions a USING filters f
WHERE a.filter_id = f.id AND a.action_type = 'webhook'
  AND NOT EXISTS (SELECT 1 FROM webhooks w
                  WHERE w.user_id = f.user_id
                    AND w.id::text = ltrim(ltrim(btrim(a.action_param), '+'), '0'));
