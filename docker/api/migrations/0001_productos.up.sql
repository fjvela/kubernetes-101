-- El catálogo. `api` 2.1.0 ya creaba esta tabla al arrancar; con IF NOT EXISTS
-- la primera migración se puede aplicar sobre una base que lleva meses viva.
CREATE TABLE IF NOT EXISTS productos (
  id     SERIAL PRIMARY KEY,
  nombre TEXT NOT NULL,
  precio NUMERIC(8,2) NOT NULL
);

INSERT INTO productos (nombre, precio)
SELECT * FROM (VALUES
  ('Camiseta', 19.90), ('Zapatillas', 64.50), ('Gorra', 12.00), ('Sudadera', 39.95)
) AS v(nombre, precio)
WHERE NOT EXISTS (SELECT 1 FROM productos);
