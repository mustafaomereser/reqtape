# replay (geçici ad)

Canlıda 5xx dönen isteği veritabanı cevaplarıyla birlikte kaydeder, yerelde **veritabanı olmadan** yeniden oynatır.

Araya HTTP ve MySQL protokolü seviyesinde girer, uygulamanın dilini bilmez. PHP, Node.js (mysql2), Python (PyMySQL) ve Go (go-sql-driver) ile test edilir.

```
go build -o replay.exe .

# Kayıt: uygulama 3307'ye bağlanır, istekler 8080'den girer
replay record --app 127.0.0.1:8000 --db 127.0.0.1:3306
replay list

# Oynatma: uygulamayı kendisi başlatır; uygulama yine 3307'ye bağlanmalı
replay run 8f3a12cd -- php -S 127.0.0.1:8000 -t public_html
```

Çıkış kodları: `0` düzeldi/aynı, `1` hâlâ hatalı/farklı, `2` çalıştırılamadı, `3` kayıt yetersiz.

## Eşleştirme

- Okumalar birebir ya da yalnızca tarih/saat farkıyla eşleşir. Kayıtta olmayan okuma hata alır ve sonuç "kayıt yetersiz" olur.
- Yazmalar aynı biçimdeyse değerleri farklı olsa da eşleşir. Kayıtta hiç yoksa başarılı varsayılır ve raporda listelenir.
- İstek dışında çalışan sorgular (açılış, havuz kontrolü) ayrı tutulur. Oynatılan istek bunlardan birini kullanırsa raporda belirtilir.

## Sınırlar

**Henüz canlı ortam için değil.**

- İstekler kaydederken tek tek işlenir; sorguyu doğru isteğe bağlamanın şimdilik tek yolu bu.
- Kayıtlar çerez, parola ve müşteri verisini **maskelemeden** içerir.
- Veritabanı olarak yalnızca MySQL/MariaDB desteklenir.
- Dış API cevapları, Redis, oturum dosyaları, saat ve rastgele değerler kaydedilmez.
- Oynatma sırasında ortam değişkenindeki vekile uyan HTTP istemcileri (curl gibi) engellenir. Diğer dış çağrılar (SMTP, stream) **gerçekten gider**.
- SSL zorunlu MySQL, `LOAD DATA LOCAL` ve WebSocket desteklenmez.

## Test

```
(cd e2e/app/node && npm install)
pip install -r e2e/app/python/requirements.txt   # başka bir Python için: REPLAY_PYTHON
REPLAY_MYSQL_BIN=D:/xampp/mysql/bin go test ./...
```

Geçici bir klasörde kendi MariaDB'sini açar, var olan veritabanlarına dokunmaz. Değişken verilmezse uçtan uca test atlanır.
