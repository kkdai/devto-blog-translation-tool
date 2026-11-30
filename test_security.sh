#!/bin/bash
set -uo pipefail

echo "🔒 Security Test - Checking for API key leaks"
echo "=============================================="
echo ""

# Check if .env is ignored by git
if git check-ignore -q .env; then
    echo "✅ .env file is properly ignored by git"
else
    echo "❌ WARNING: .env file is NOT ignored by git!"
    exit 1
fi

# Check if .env exists (non-fatal in CI or fresh clone environments)
if [ -f .env ]; then
    echo "✅ .env file exists locally"
else
    echo "ℹ️  .env file not found (non-fatal; expected in CI or fresh clone)"
fi

# Check if .env.example exists
if [ -f .env.example ]; then
    echo "✅ .env.example template exists"
else
    echo "❌ .env.example not found"
    exit 1
fi

# Search for potential secret patterns in git-tracked files (safe for filenames with spaces)
echo ""
echo "Searching for secret patterns in git-tracked files..."

secret_found=0

# Pattern 1: Hardcoded DEVTO_API_KEY / GEMINI_API_KEY assignments (ignoring empty/placeholder values)
# Pattern 2: Google API keys (AIza...)
# Pattern 3: GCP Service Account JSON credentials or private key blocks
while IFS= read -r -d '' file; do
    case "$file" in
        .env.example|test_security.sh)
            continue
            ;;
    esac

    if [ ! -f "$file" ]; then
        continue
    fi

    # Check DEVTO_API_KEY / GEMINI_API_KEY with non-placeholder values
    if matches=$(grep -nE '(DEVTO_API_KEY|GEMINI_API_KEY)=[^[:space:]"'"'"'#]+' "$file" 2>/dev/null \
        | grep -Ev '(DEVTO_API_KEY|GEMINI_API_KEY)=(your_|<|\$|example|dummy|test|placeholder|xxx)' || true); then
        if [ -n "$matches" ]; then
            echo "❌ Potential API key assignment in $file:"
            echo "$matches"
            secret_found=1
        fi
    fi

    # Check Google API keys (AIza...)
    if matches=$(grep -nE 'AIza[0-9A-Za-z_-]{35}' "$file" 2>/dev/null || true); then
        if [ -n "$matches" ]; then
            echo "❌ Potential Google API key in $file:"
            echo "$matches"
            secret_found=1
        fi
    fi

    # Check GCP Service Account JSON or PEM private key blocks
    if matches=$(grep -nE '("type"[[:space:]]*:[[:space:]]*"service_account"|-----BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY-----)' "$file" 2>/dev/null || true); then
        if [ -n "$matches" ]; then
            echo "❌ Potential GCP service account or private key in $file:"
            echo "$matches"
            secret_found=1
        fi
    fi
done < <(git ls-files -z)

if [ "$secret_found" -ne 0 ]; then
    echo ""
    echo "❌ WARNING: Potential secrets found in tracked files!"
    exit 1
fi
echo "✅ No secret patterns found in tracked files"

# Delegate to gitleaks as well when installed locally
if command -v gitleaks >/dev/null 2>&1; then
    echo ""
    echo "Running gitleaks secret scan..."
    if gitleaks detect --no-banner --source . --redact; then
        echo "✅ gitleaks scan passed"
    else
        echo "❌ WARNING: gitleaks detected potential secrets!"
        exit 1
    fi
else
    echo "ℹ️  gitleaks not installed locally; skipping local gitleaks scan (enforced in CI)"
fi

echo ""
echo "=============================================="
echo "✅ All security checks passed!"
echo "Your API keys are safe and protected."
