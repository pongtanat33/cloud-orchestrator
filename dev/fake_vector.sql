-- A stand-in for pgvector where the extension is not installed: the same text
-- format and <=> operator, without dimensions or speed. Tests only.
create domain extensions.vector as text;
create function extensions.cosine_distance(a text, b text) returns float8 language sql immutable as $$
  select 1 - sum(x::float8 * y::float8) / (sqrt(sum(x::float8 ^ 2)) * sqrt(sum(y::float8 ^ 2)))
  from rows from (jsonb_array_elements_text(a::jsonb), jsonb_array_elements_text(b::jsonb)) as t(x, y)
$$;
create operator extensions.<=> (leftarg = text, rightarg = text, function = extensions.cosine_distance);
