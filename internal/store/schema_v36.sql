-- v36 (LIA-724): the review-decision record (the review-rules
-- rollout, R1; docs/review-rules-design.md). The row's declared
-- review decision (class / reviewer / reason / rule / decided_by)
-- as JSON text; NULL = no decision recorded (the pre-routing world:
-- the reviewer field alone decides the gate, byte-for-byte).
-- Board-written (the routing, the reflexes, the owner's naming) —
-- no face sets the column directly.
ALTER TABLE tasks ADD COLUMN review_decision_json TEXT;
