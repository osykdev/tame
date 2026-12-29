#!/usr/bin/env bash
set -euo pipefail

DEMO_DIR="${1:-./demo-downloads}"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"

touch \
  "$DEMO_DIR/IMG_8492_receipt.pdf" \
  "$DEMO_DIR/taxi_2026_03_12.png" \
  "$DEMO_DIR/cafe_receipt_0314.jpg" \
  "$DEMO_DIR/acme_spec_v2.docx" \
  "$DEMO_DIR/acme_wireframe_final.fig" \
  "$DEMO_DIR/q4_board_deck.pptx" \
  "$DEMO_DIR/meeting_notes_2026_03.md" \
  "$DEMO_DIR/backup_archive_2025.zip"

echo "Prepared sample folder at $DEMO_DIR"
