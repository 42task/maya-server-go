ALTER TABLE gb_cartridge
  ADD COLUMN admin_rating DECIMAL(3,1) NULL CHECK (admin_rating BETWEEN 1 AND 10);
