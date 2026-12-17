-- Deals: the price on Steam, to compare with the price shown (which may be at another shop). Read at every refresh in
-- one batched ITAD call for the Steam shop alone, also when the owner left Steam out of the stores to include.
--   deal_price / wish_price   steam_price (cents of the row's currency) and steam_cut (percent) are Steam's current
--                             offer; NULL when Steam does not sell the game (or before the first refresh after this).
ALTER TABLE deal_price ADD COLUMN steam_price INTEGER CHECK (steam_price >= 0);
ALTER TABLE deal_price ADD COLUMN steam_cut INTEGER CHECK (steam_cut BETWEEN 0 AND 100);
ALTER TABLE wish_price ADD COLUMN steam_price INTEGER CHECK (steam_price >= 0);
ALTER TABLE wish_price ADD COLUMN steam_cut INTEGER CHECK (steam_cut BETWEEN 0 AND 100);
