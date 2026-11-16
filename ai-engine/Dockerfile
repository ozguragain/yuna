# ai-engine — FastAPI servisi (yalnız SQL üretir, DB'ye bağlanmaz).
# Taban imaj: python:3.12-slim. Yerel Python 3.14 DEĞİL (chromadb/onnxruntime
# wheel'leri 3.14 için yok) — WEEK1 "bilinen tuzaklar".
FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    TZ=Europe/Istanbul

WORKDIR /app

# Bağımlılıklar önce: kod değişince pip katmanı cache'te kalsın.
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY app ./app
COPY scripts ./scripts

# Root olmayan kullanıcı (slim imajda zaten "app" yok, kendimiz yaratıyoruz).
RUN useradd --create-home --uid 10001 app
USER app

# 0.0.0.0: ağ içindeki diğer container'lar erişebilsin. Host'a publish YOK.
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]
