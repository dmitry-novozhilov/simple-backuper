# Simple Backuper v3: guía de inicio rápido

Vas a crear una copia de un archivo, verificarla y restaurar el archivo con otro nombre. Ejecuta los pasos en una misma terminal de Linux. Si aún no tienes el programa, ejecuta `make build install` desde el directorio del código fuente de v3 (necesitas Go 1.21 o posterior y make). Comprueba la instalación con `simple-backuper version`.

El idioma se elige según la primera variable no vacía: `LC_ALL`, luego `LC_MESSAGES` y por último `LANG`. Si no se indica un idioma o no es compatible, se usa el inglés. Ejemplo para una sola ejecución: `LC_ALL=es_ES.UTF-8 simple-backuper help`.

## 1. Prepara un archivo y su configuración

```sh
demo=$(mktemp -d)
cfg="$demo/config"
mkdir "$demo/source"
printf '%s\n' 'Simple Backuper v3' > "$demo/source/note.txt"
cat > "$cfg" <<EOF
{
  "storage": "$demo/storage",
  "files": { "$demo/source": 5 }
}
EOF
```

El directorio temporal es solo para la prueba. El ejemplo no modifica la configuración habitual (`~/.simple-backuper/config`). Para tus copias reales, indica en `storage` un directorio de otro disco o un destino S3, y en `files` las rutas que quieras proteger.

Para ver las prioridades efectivas, abre el árbol de archivos locales con `simple-backuper configure --config "$cfg"`. También puedes cambiar la prioridad: 0 excluye la ruta de la copia. En la interfaz gráfica se usa el mismo comando.

## 2. Crea y verifica la copia

**Guarda la contraseña en un lugar seguro, separado de este equipo.** La orden `init` te pedirá la nueva contraseña dos veces. Si la pierdes, no podrás descifrar las copias, ni siquiera con el archivo de configuración original. Para cambiarla con `rekey` necesitas la contraseña actual.

```sh
simple-backuper init --config "$cfg"
simple-backuper backup --config "$cfg" --name initial --verbose
simple-backuper check --config "$cfg" --decrypt --disk --backup initial
```

Introduce de nuevo la contraseña cuando la verificación la solicite: `--decrypt` comprueba los datos almacenados al descifrarlos y `--disk` compara los archivos de origen con la copia `initial`. Comprueba que cada orden termine sin errores antes de continuar. No modifiques el archivo de origen: si hay diferencias, la verificación termina con el código 1.

## 3. Restaura un solo archivo

Revisa primero la simulación: sin `--write` no se escribe nada. La opción `--to` indica el nombre que tendrá el archivo restaurado, no el directorio que lo contiene.

```sh
simple-backuper restore --config "$cfg" --backup initial --path "$demo/source/note.txt" --to "$demo/restored.txt"
```

Si el destino es correcto, repite la orden con permiso de escritura y compara el contenido:

```sh
simple-backuper restore --config "$cfg" --backup initial --path "$demo/source/note.txt" --to "$demo/restored.txt" --write
cmp "$demo/source/note.txt" "$demo/restored.txt"
```

Si los archivos son idénticos, `cmp` no muestra nada y devuelve 0. Para restaurar desde otro equipo solo necesitas acceso al almacenamiento, una configuración con su ubicación (y los parámetros S3, si corresponden) y la contraseña. No vuelvas a ejecutar `init`.

[Manual completo en inglés](README.md)
