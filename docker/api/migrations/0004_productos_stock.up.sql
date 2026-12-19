-- Con valor por defecto: la `api` que no conoce la columna sigue insertando.
ALTER TABLE productos ADD COLUMN stock INTEGER NOT NULL DEFAULT 0;
