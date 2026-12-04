#!/usr/bin/env bash
set -euo pipefail

# Vérifie que les fichiers présents à l'origine dans les répertoires
# sélectionnés existent désormais sous server/ au même chemin relatif.
#
# Usage :
#   bash verify-server-move.sh [référence-git]
#
# Exemple :
#   bash verify-server-move.sh origin/main
#
# Le script ne modifie aucun fichier et ne lance pas git fetch.
# Il faut que la référence choisie existe localement.

REF="${1:-origin/main}"

if ! git rev-parse --show-toplevel >/dev/null 2>&1; then
  echo "Erreur : lance ce script depuis un dépôt Git." >&2
  exit 2
fi

ROOT="$(git rev-parse --show-toplevel)"
cd "$ROOT"

if ! git rev-parse --verify "${REF}^{commit}" >/dev/null 2>&1; then
  echo "Erreur : référence Git introuvable : $REF" >&2
  echo "Rafraîchis d’abord les références du dépôt, puis relance le script." >&2
  exit 2
fi

missing=0
duplicates=0
checked=0

check_tree() {
  local source_prefix="$1"
  local target_prefix="$2"
  local path relative target

  while IFS= read -r path; do
    [[ -z "$path" ]] && continue
    relative="${path#"$source_prefix"/}"
    target="${target_prefix}/${relative}"
    checked=$((checked + 1))

    if [[ ! -e "$target" ]]; then
      printf 'MANQUANT  %s  ->  %s\n' "$path" "$target"
      missing=$((missing + 1))
    fi

    if [[ -e "$path" ]]; then
      printf 'ANCIEN EMPLACEMENT ENCORE PRÉSENT  %s\n' "$path"
      duplicates=$((duplicates + 1))
    fi
  done < <(git ls-tree -r --name-only "$REF" -- "$source_prefix")
}

echo "Référence de comparaison : $REF"
echo "Dépôt : $ROOT"
echo

check_tree "cmd" "server/cmd"
check_tree "internal" "server/internal"
check_tree "admin" "server/admin"
check_tree "docs" "server/docs"

for file in Dockerfile go.mod go.sum schema.sql; do
  if git cat-file -e "${REF}:${file}" 2>/dev/null; then
    checked=$((checked + 1))
    if [[ ! -e "server/$file" ]]; then
      printf 'MANQUANT  %s  ->  server/%s\n' "$file" "$file"
      missing=$((missing + 1))
    fi
    if [[ -e "$file" ]]; then
      printf 'ANCIEN EMPLACEMENT ENCORE PRÉSENT  %s\n' "$file"
      duplicates=$((duplicates + 1))
    fi
  fi
done

echo
echo "Fichiers contrôlés : $checked"
echo "Fichiers manquants : $missing"
echo "Anciens chemins encore présents : $duplicates"

if (( missing > 0 )); then
  echo "Résultat : éCHEC — examine les fichiers manquants avant toute autre étape."
  exit 1
fi

echo "Résultat : aucun fichier d’origine contrôlé ne manque sous server/."
if (( duplicates > 0 )); then
  echo "Attention : certains fichiers existent aussi à leur ancien emplacement."
fi