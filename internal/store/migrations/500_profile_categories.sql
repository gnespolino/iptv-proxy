-- Per-profile category choice (on top of the catalog-wide hidden flag, which always wins).
-- category_mode 'all': the profile sees every category except those listed in profile_categories.
-- category_mode 'selected': the profile sees only the categories listed in profile_categories.
ALTER TABLE profiles ADD COLUMN category_mode TEXT NOT NULL DEFAULT 'all';

CREATE TABLE profile_categories (
    profile_id  INTEGER NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    category_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
    PRIMARY KEY (profile_id, category_id)
) WITHOUT ROWID;
