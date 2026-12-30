create table grids (
    name    text primary key check (name ~ '^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+(\.(lb8|b8))?\.ugrid$'), -- <family>/<file>
    bc_file text not null default '' check (bc_file = '' or bc_file ~ '^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$'),
    sha256  text not null check (sha256 ~ '^[0-9a-f]{64}$'),
    bytes   bigint not null check (bytes > 0),
    nnodes  bigint not null,
    ncells  bigint not null
);

create table cases (
    id           bigint generated always as identity primary key,
    campaign     text not null check (campaign <> ''),
    label        text not null check (label <> ''),  -- what makes this case different from the others
    grid         text not null references grids(name),
    flow_from    bigint references cases(id),        -- case whose flow file is the initial condition
    commit       text not null check (commit ~ '^[0-9a-f]{40}$'),
    patched      boolean not null,                   -- true: build.patch is among the files
    input        jsonb not null,                     -- all input parameters, defaults included
    metrics      jsonb not null default '{}'::jsonb, -- final scalar metrics of the solver
    system       text not null check (system <> ''),
    status       text not null check (status in ('converged', 'max_iterations', 'stopped')),
    started_at   timestamptz not null,
    finished_at  timestamptz not null,
    uploaded     boolean not null default false,     -- true when all files of the first push are in S4
    bytes        bigint not null default 0,          -- size of its files after the last finished push
    stored_bytes bigint not null default 0           -- size of their compressed pieces in S4
);
create index on cases (campaign);
create index on cases (grid);
