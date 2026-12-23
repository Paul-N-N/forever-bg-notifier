# Python companion

`companion.py` is a first-class alternative to the Go companion in
`../go-companion/`: same `config.json` schema, same signal wire protocol
(see `../SPEC.md`), same flags (`--status`, `--test-discord`, `--dry-run`,
`--once`, `--self-test`). Use whichever you prefer — the Go binary is a
single Windows exe with no dependencies; this version runs anywhere
Python 3.10+ does, including WSL against a Windows WoW install.

```powershell
py -m pip install -r requirements.txt
py companion.py --config config.json
```

```bash
python3 -m pip install -r requirements.txt   # or a venv
python3 companion.py --config config.json
```

Pillow (in `requirements.txt`) is optional but recommended: it enables
fast decoding and JPEG/PNG signal screenshots. Without it, a built-in
stdlib TGA decoder is used.

Copy `../go-companion/config.example.json` to `config.json` and set
`webhook_url`, `mention_user_id`, and `screenshots_dir` (see the main
README's Configuration table). Keep `config.json` private — it holds
your webhook secret.
