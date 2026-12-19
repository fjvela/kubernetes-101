-- api 2.2.0 busca por correo sin que importen mayúsculas ni espacios. Expand:
-- la columna nueva admite nulos, la vieja se queda, y las filas de antes se
-- rellenan en la misma migración.
ALTER TABLE clientes ADD COLUMN email_norm TEXT;

UPDATE clientes SET email_norm = lower(btrim(email)) WHERE email_norm IS NULL;
