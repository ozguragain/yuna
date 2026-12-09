# ai-engine — FastAPI servisi (yalnız SQL üretir, DB'ye bağlanmaz).
# Taban imaj: python:3.12-slim. Yerel Python 3.14 DEĞİL (chromadb/onnxruntime
# wheel'leri 3.14 için yok).
FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    TZ=Europe/Istanbul

WORKDIR /app

# tzdata ensures ZoneInfo("Europe/Istanbul") works in python:3.12-slim without UTC drift.
RUN apt-get update && apt-get install -y --no-install-recommends tzdata \
    && rm -rf /var/lib/apt/lists/*

# Bağımlılıklar önce: kod değişince pip katmanı cache'te kalsın.
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

# The weights must land in the image: the default cache is /tmp/fastembed_cache and
# /tmp never reaches a layer, so every container start would re-download ~0.2 GB.
# Kept before COPY app/scripts so code edits never re-download the ONNX weights.
ENV FASTEMBED_CACHE_PATH=/app/.cache/fastembed
RUN python -c "from fastembed import TextEmbedding; \
    TextEmbedding('sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2')" && \
    python -c "from fastembed import TextEmbedding; \
    TextEmbedding('sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2', \
        local_files_only=True)"

COPY app ./app
COPY scripts ./scripts

# Root olmayan kullanıcı (slim imajda zaten "app" yok, kendimiz yaratıyoruz).
RUN useradd --create-home --uid 10001 app && chmod -R a+rX /app/.cache
USER app

# 0.0.0.0: ağ içindeki diğer container'lar erişebilsin. Host'a publish YOK.
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]
