CREATE TABLE public.pod_templates (
    name       text        NOT NULL,
    spec       jsonb       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT pod_templates_pkey PRIMARY KEY (name)
);
