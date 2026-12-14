-- Reference Scenario Detail Database initialization for CBSE alpha4.
--
-- This SQL is copied into /docker-entrypoint-initdb.d by the reference image
-- Dockerfile and executed once by the official PostgreSQL first-start
-- initialization, as the configured POSTGRES_USER account. It creates the
-- ruled R2 design-layer schema - the four per-parameter entry tables
-- (arrival_rate, service_rate, run_duration, scenario_seed), the recipes
-- locator table (one foreign key per parameter), and the
-- simulation_parameters view over their join - documents the required
-- access through explicit grants to the owning account, and inserts the
-- four immutable baseline rows. The values are checked in as fixed,
-- reproducible image inputs; they are never regenerated during image build,
-- container startup, or a smoke run.
--
-- The scenario seed is stored as BIGINT (Go int64) with the accepted range
-- 0..9223372036854775807; it is a required design value supplied through the
-- same entry/recipe workflow as the other parameters (the retired name
-- seed_policy is gone; there is no compatibility alias).
--
-- The Experimental Design Service's write surface is exactly the entry
-- tables and recipes: it assigns new ids >= 5 and upserts its own rows
-- (live locators) in one transaction. Baseline ids 1-4 are read-only in all
-- five tables; they remain the reference baseline. The recipes table carries
-- the per-recipe artifact output mode (image, configmap, or both) with the
-- legacy image default: the EDS emits recipe_info.artifact_mode explicitly
-- for new recipes, and an absent value on the wire means image for legacy
-- producers. There is no in-place migration for a pre-artifact_mode
-- recipes table; fresh installs only.
--
-- The view is the renamed model-parameter view: it projects
-- (parameterset_id, arrival_rate, service_rate, run_duration,
-- scenario_seed) over recipes joined with the four entry tables. The
-- Experimental Design Service resolves the scenario seed through this view
-- before publishing a scenario batch, and the Translator reads the three
-- model parameters through its single predefined parameterized lookup
-- (the lookup carries no seed and the generated scenario file carries no
-- seed copy).

CREATE TABLE IF NOT EXISTS public.arrival_rate (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));
CREATE TABLE IF NOT EXISTS public.service_rate (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));
CREATE TABLE IF NOT EXISTS public.run_duration (id INTEGER PRIMARY KEY CHECK (id > 0), value INTEGER NOT NULL CHECK (value > 0));
CREATE TABLE IF NOT EXISTS public.scenario_seed (id BIGINT PRIMARY KEY CHECK (id > 0), value BIGINT NOT NULL CHECK (value >= 0));
CREATE TABLE IF NOT EXISTS public.recipes (
    parameterset_id INTEGER PRIMARY KEY CHECK (parameterset_id > 0),
    arrival_rate_id INTEGER NOT NULL REFERENCES public.arrival_rate(id),
    service_rate_id INTEGER NOT NULL REFERENCES public.service_rate(id),
    run_duration_id INTEGER NOT NULL REFERENCES public.run_duration(id),
    scenario_seed_id  BIGINT NOT NULL REFERENCES public.scenario_seed(id),
    artifact_mode TEXT NOT NULL DEFAULT 'image' CHECK (artifact_mode IN ('image', 'configmap', 'both'))
);
CREATE OR REPLACE VIEW public.simulation_parameters AS
    SELECT r.parameterset_id,
           a.value AS arrival_rate,
           s.value AS service_rate,
           d.value AS run_duration,
           p.value AS scenario_seed
    FROM public.recipes r
    JOIN public.arrival_rate a ON a.id = r.arrival_rate_id
    JOIN public.service_rate  s ON s.id = r.service_rate_id
    JOIN public.run_duration  d ON d.id = r.run_duration_id
    JOIN public.scenario_seed   p ON p.id = r.scenario_seed_id;

GRANT USAGE ON SCHEMA public TO CURRENT_USER;
GRANT SELECT ON TABLE public.simulation_parameters TO CURRENT_USER;
GRANT SELECT, INSERT, UPDATE ON TABLE public.arrival_rate TO CURRENT_USER;
GRANT SELECT, INSERT, UPDATE ON TABLE public.service_rate TO CURRENT_USER;
GRANT SELECT, INSERT, UPDATE ON TABLE public.run_duration TO CURRENT_USER;
GRANT SELECT, INSERT, UPDATE ON TABLE public.scenario_seed TO CURRENT_USER;
GRANT SELECT, INSERT, UPDATE ON TABLE public.recipes TO CURRENT_USER;

-- The immutable baseline (ids 1-4, read-only in all five tables; the EDS
-- id-space starts at 5). The view computes the baseline rows exactly:
-- (1,2,4,100,1001) (2,3,5,120,1002) (3,4,7,150,1003) (4,5,8,180,1004).
INSERT INTO public.arrival_rate (id, value) VALUES
    (1, 2),
    (2, 3),
    (3, 4),
    (4, 5);
INSERT INTO public.service_rate (id, value) VALUES
    (1, 4),
    (2, 5),
    (3, 7),
    (4, 8);
INSERT INTO public.run_duration (id, value) VALUES
    (1, 100),
    (2, 120),
    (3, 150),
    (4, 180);
INSERT INTO public.scenario_seed (id, value) VALUES
    (1, 1001),
    (2, 1002),
    (3, 1003),
    (4, 1004);
INSERT INTO public.recipes
    (parameterset_id, arrival_rate_id, service_rate_id, run_duration_id, scenario_seed_id)
VALUES
    (1, 1, 1, 1, 1),
    (2, 2, 2, 2, 2),
    (3, 3, 3, 3, 3),
    (4, 4, 4, 4, 4);
