-- Store money as integer minor units (cents). Floating point cannot represent
-- most decimal amounts exactly, so all arithmetic happens on BIGINT cents.
ALTER TABLE orders RENAME COLUMN total_price TO total_cents;
ALTER TABLE orders ALTER COLUMN total_cents DROP DEFAULT;
ALTER TABLE orders ALTER COLUMN total_cents TYPE BIGINT USING round(total_cents * 100)::BIGINT;
ALTER TABLE orders ALTER COLUMN total_cents SET DEFAULT 0;
ALTER TABLE orders ADD CONSTRAINT orders_total_cents_nonnegative CHECK (total_cents >= 0);

ALTER TABLE order_items RENAME COLUMN unit_price TO unit_price_cents;
ALTER TABLE order_items ALTER COLUMN unit_price_cents TYPE BIGINT USING round(unit_price_cents * 100)::BIGINT;
ALTER TABLE order_items RENAME COLUMN total_price TO total_cents;
ALTER TABLE order_items ALTER COLUMN total_cents TYPE BIGINT USING round(total_cents * 100)::BIGINT;

ALTER TABLE payments RENAME COLUMN amount TO amount_cents;
ALTER TABLE payments ALTER COLUMN amount_cents TYPE BIGINT USING round(amount_cents * 100)::BIGINT;
ALTER TABLE payments ADD CONSTRAINT payments_amount_cents_positive CHECK (amount_cents > 0);

ALTER TABLE inventory RENAME COLUMN unit_price TO unit_price_cents;
ALTER TABLE inventory ALTER COLUMN unit_price_cents TYPE BIGINT USING round(unit_price_cents * 100)::BIGINT;
ALTER TABLE inventory ADD CONSTRAINT inventory_unit_price_cents_nonnegative CHECK (unit_price_cents >= 0);
