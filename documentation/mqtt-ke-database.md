# Cara Kerja Dashboard Mengambil Data MQTT dan Menyimpannya ke Database

Dokumen ini menjelaskan alur data dari ESP8266 sampai tersimpan di MySQL, lengkap dengan
file dan fungsi yang berperan di dashboard Go Fiber.

## Ringkasan

Dashboard **tidak mengambil data dengan cara polling ke perangkat**. Server berlangganan
(subscribe) ke broker MQTT, lalu setiap payload yang masuk diproses dan disimpan memakai GORM.

Alur singkatnya:

```text
ESP8266 publish MQTT
        |
        v
Broker MQTT (HiveMQ)
        |
        v
Subscriber Go (paho.mqtt.golang)  -> validasi payload
        |
        v
GORM (config.DB.Create / OnConflict)
        |
        v
MySQL (smart_greenhouse)
        |
        +--> WebSocket /ws  -> dashboard real-time
        +--> REST API       -> grafik & riwayat
```

Topik MQTT yang masuk dan disimpan ke database:

| Topik | Isi | Tabel tujuan |
|---|---|---|
| `<prefix>/sensors` | Suhu, kelembapan udara, kelembapan tanah, cahaya | `sensor_readings` |
| `<prefix>/status/daily` | Total detik cahaya dan jumlah siram hari ini | `daily_summaries` |
| `<prefix>/actuators/<kode>/state` | Status `ON`/`OFF` dari perangkat | `actuators` + `actuator_logs` |

## Diagram Urutan

```mermaid
sequenceDiagram
    participant ESP as ESP8266
    participant Broker as Broker MQTT
    participant Sub as Subscriber Go
    participant DB as MySQL
    participant WS as WebSocket Hub
    participant Browser as Browser

    ESP->>Broker: publish <prefix>/sensors
    Broker->>Sub: kirim payload (QoS 1)
    Sub->>Sub: parsing JSON + validasi field
    Sub->>DB: INSERT sensor_readings (tiap SENSOR_SAVE_INTERVAL)
    Sub->>Sub: hitung moving average + z-score
    Sub->>WS: Broadcast event "sensor"
    WS->>Browser: data live
    Browser->>Sub: GET /api/sensors/history
    Sub->>DB: SELECT sensor_readings
    DB-->>Browser: data grafik + MA/z-score
```

## File Utama

| File | Peran |
|---|---|
| `dashboard/bootstrap/app.go` | Urutan startup: config, database, migrasi, route, lalu MQTT |
| `dashboard/config/database.go` | Membuat koneksi GORM ke MySQL (`config.DB`) |
| `dashboard/database/migrations/migrate.go` | Membuat tabel dari model (`AutoMigrate`) |
| `dashboard/app/services/mqtt/client.go` | Koneksi ke broker dan callback saat terhubung |
| `dashboard/app/services/mqtt/subscriber.go` | Subscribe topik dan handler pesan masuk |
| `dashboard/app/models/sensor_reading.go` | Model tabel `sensor_readings` |
| `dashboard/app/services/mqtt/daily.go` | Upsert rekap harian ke `daily_summaries` |
| `dashboard/app/services/mqtt/publisher.go` | Simpan status aktuator + log; publish perintah |
| `dashboard/app/services/mqtt/analysis.go` | Moving average, z-score, dan load riwayat awal |
| `dashboard/app/services/websocket/hub.go` | Broadcast data ke semua browser |
| `dashboard/public/js/app.js` | Load data awal lewat API dan menerima update WebSocket |
| `code/smartgreenhouse.ino` | Publish data sensor, status harian, dan status aktuator |

## 1. Startup: Database Disiapkan Sebelum MQTT

Di `dashboard/bootstrap/app.go:30-35`, aplikasi menjalankan urutan berikut:

```go
func NewApp() *fiber.App {
	// 1. Konfigurasi & database
	config.Load()
	config.ConnectDatabase()
	migrations.Run(config.DB)
	seeders.Run(config.DB)
```

`config.Load()` membaca `.env` dan menetapkan `time.Local` ke `Asia/Jakarta`
(`dashboard/config/config.go:13-21`). Karena itu `time.Now()` di subscriber menghasilkan
waktu WIB.

`config.ConnectDatabase()` membuat koneksi MySQL dan menyimpannya di variabel global
`config.DB` (`dashboard/config/database.go:12-34`). Koneksi memakai
`parseTime=True&loc=Local` agar kolom waktu dibaca sebagai `time.Time` sesuai zona lokal.

`migrations.Run()` memanggil `AutoMigrate` untuk semua model, termasuk
`SensorReading`, `DailySummary`, `Actuator`, dan `ActuatorLog`
(`dashboard/database/migrations/migrate.go:12-25`).

Setelah route dipasang, MQTT baru dihubungkan:

```go
// dashboard/bootstrap/app.go:81-86
// 6. MQTT + otomasi
autoEngine := automation.NewEngine(mqtt.SetActuator)
mqtt.OnSensor = autoEngine.Evaluate
mqtt.Connect()
```
//
## 2. Koneksi dan Subscription MQTT

### 2.1 Membuat koneksi

`dashboard/app/services/mqtt/client.go:30-65` membuat client Paho:

```go
func Connect() {
	prefix = strings.Trim(config.Env("MQTT_TOPIC_PREFIX", "greenhouse/demo"), "/")
	loadHistory() // isi jendela moving average / z-score dari database

	opts := paho.NewClientOptions().
		AddBroker(config.Env("MQTT_BROKER", "tcp://broker.hivemq.com:1883")).
		SetClientID(fmt.Sprintf("%s-%d", config.Env("MQTT_CLIENT_ID", "smart-greenhouse-web"), time.Now().Unix())).
		SetKeepAlive(30 * time.Second).
		SetCleanSession(true).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second)

	opts.SetOnConnectHandler(func(c paho.Client) {
		log.Println("MQTT terhubung, prefix topic:", prefix)
		subscribeAll(c)
		PublishThresholds()
		PublishLimits()
		websocket.H.Broadcast("mqtt", map[string]bool{"connected": true})
	})

	client = paho.NewClient(opts)
	client.Connect()
}
```

Poin penting:

- `MQTT_TOPIC_PREFIX` di `.env` harus sama dengan `MQTT_PREFIX` di sketch ESP8266.
- `SetAutoReconnect(true)` dan `SetConnectRetry(true)` membuat server tetap berjalan
  walaupun broker sempat mati.
- Subscription dilakukan di `OnConnectHandler`, jadi otomatis dipasang ulang setiap
  reconnect.
- `loadHistory()` mengisi jendela analisis dari data terakhir di database, bukan dari
  topik MQTT.

### 2.2 Daftar topik

`dashboard/app/services/mqtt/subscriber.go:27-43` mendaftarkan tiga topik masuk:

```go
func subscribeAll(c paho.Client) {
	handlers := map[string]paho.MessageHandler{
		Topic("sensors"):                 handleSensor,        // JSON dari ESP32
		Topic("actuators", "+", "state"): handleActuatorState, // "ON"/"OFF" dari ESP32
		Topic("status", "daily"):         handleDailyStatus,   // progres harian dari ESP32
	}

	for topic, handler := range handlers {
		token := c.Subscribe(topic, 1, handler) // QoS 1
		token.Wait()
		if err := token.Error(); err != nil {
			log.Printf("Gagal subscribe %s: %v", topic, err)
			continue
		}
		log.Println("Subscribe:", topic)
	}
}
```

`Topic("sensors")` menghasilkan `<prefix>/sensors`. Wildcard `+` pada
`actuators/+/state` cocok untuk semua kode aktuator (`pump`, `fan`, `light`).

## 3. Alur Data Sensor (`<prefix>/sensors`)

### 3.1 ESP8266 mengirim data

Di `code/smartgreenhouse.ino`, topik disusun di `topikSensor()` (baris 154-156) dan
payload dikirim setiap 5 detik (`INTERVAL_KIRIM_SENSOR`, baris 61):

```cpp
void kirimSensor() {
  if (!mqtt.connected()) return;

  char payload[128];
  snprintf(payload, sizeof(payload),
           "{\"temperature\":%.1f,\"humidity\":%.1f,\"soil\":%d,\"light\":%.0f}",
           suhuKirim, rhKirim, moisture,
           ldrTerangStabil ? LUX_TERANG : LUX_GELAP);

  mqtt.publish(topikSensor().c_str(), payload);
}
```

Contoh payload:

```json
{"temperature":28.5,"humidity":70.2,"soil":45,"light":600}
```

Topik lengkapnya:

```text
<MQTT_TOPIC_PREFIX>/sensors
```

### 3.2 Subscriber memvalidasi payload

Handler ada di `dashboard/app/services/mqtt/subscriber.go:77-122`:

```go
func handleSensor(_ paho.Client, msg paho.Message) {
	var p struct {
		Temperature *float64 `json:"temperature"`
		Humidity    *float64 `json:"humidity"`
		Soil        *float64 `json:"soil"`
		Light       *float64 `json:"light"`
	}
	if err := json.Unmarshal(msg.Payload(), &p); err != nil {
		log.Printf("Payload sensor bukan JSON yang valid: %s", msg.Payload())
		return
	}
	if p.Temperature == nil || p.Humidity == nil || p.Soil == nil || p.Light == nil {
		log.Printf("Payload sensor belum lengkap: %s", msg.Payload())
		return
	}

	reading := models.SensorReading{
		Temperature: *p.Temperature,
		Humidity:    *p.Humidity,
		Soil:        *p.Soil,
		Light:       *p.Light,
		CreatedAt:   time.Now(),
	}

	// 1. Simpan ke database (dibatasi interval supaya tabel tidak membengkak)
	if shouldSave() {
		if err := config.DB.Create(&reading).Error; err != nil {
			log.Println("Gagal menyimpan data sensor:", err)
		}
	}

	// 2. Olah data, lalu kirim ke semua browser lewat WebSocket
	event := analyze(reading)
	websocket.H.Broadcast("sensor", event)

	// 3. Jalankan otomasi di goroutine terpisah
	if OnSensor != nil {
		go OnSensor(reading)
	}
}
```

Detail penting:

- Field memakai pointer (`*float64`) supaya payload yang tidak punya salah satu sensor
  bisa dideteksi sebagai `nil`, bukan otomatis menjadi `0`.
- JSON yang rusak atau tidak lengkap hanya dicatat di log dan **tidak** disimpan.
- `CreatedAt` diisi `time.Now()` (zona `Asia/Jakarta` karena `config.Load()`).
- Data tetap diproses untuk WebSocket dan otomasi walaupun sedang tidak masuk masa simpan.

### 3.3 Throttle penyimpanan

ESP8266 mengirim tiap 5 detik, tetapi tabel tidak perlu menampung semuanya. Penyimpanan
dibatasi oleh `shouldSave()` di `subscriber.go:160-171`:

```go
func shouldSave() bool {
	interval := time.Duration(config.EnvInt("SENSOR_SAVE_INTERVAL", 10)) * time.Second

	saveMu.Lock()
	defer saveMu.Unlock()

	if time.Since(lastSave) < interval {
		return false
	}
	lastSave = time.Now()
	return true
}
```

Konsekuensinya:

- Default `SENSOR_SAVE_INTERVAL=10` detik, jadi kira-kira satu dari dua pesan sensor
  yang disimpan.
- Pesan yang tidak disimpan tetap dikirim ke browser lewat WebSocket.
- Nilai `lastSave` hanya ada di memori. Setelah server restart, pesan pertama langsung
  disimpan.

### 3.4 Insert ke MySQL

Baris `config.DB.Create(&reading)` memakai GORM. Model-nya ada di
`dashboard/app/models/sensor_reading.go:6-13`:

```go
type SensorReading struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Temperature float64   `json:"temperature"` // suhu udara (°C)
	Humidity    float64   `json:"humidity"`    // kelembapan udara (%)
	Soil        float64   `json:"soil"`        // kelembapan tanah (%)
	Light       float64   `json:"light"`       // intensitas cahaya (LDR)
	CreatedAt   time.Time `gorm:"index" json:"created_at"`
}
```

GORM menurunkan nama tabel dari nama struct menjadi `sensor_readings`. Kolom yang
dibuat kurang lebih:

```sql
CREATE TABLE sensor_readings (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  temperature DOUBLE,
  humidity DOUBLE,
  soil DOUBLE,
  light DOUBLE,
  created_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_sensor_readings_created_at (created_at)
);
```

Detail tipe, nullability, dan nama indeks dapat berbeda tergantung versi GORM/MySQL,
tetapi kolomnya mengikuti model di atas.

### 3.5 Setelah data disimpan

Masih di `handleSensor`, setelah insert:

1. `analyze(reading)` menghitung moving average dan z-score untuk keempat sensor
   (`dashboard/app/services/mqtt/analysis.go:26-49`).
2. Hasilnya digabung ke struct `SensorEvent` dan dikirim ke semua browser melalui
   `websocket.H.Broadcast("sensor", event)`.
3. `OnSensor(reading)` menjalankan automation engine di goroutine terpisah
   (`dashboard/app/services/automation/engine.go:25-57`). Untuk pompa, kipas, dan lampu,
   engine tidak mengirim perintah karena ketiganya dikelola langsung oleh ESP8266.

Perlu dicatat: analisis MA/z-score memakai **setiap pesan MQTT yang masuk**, bukan hanya
baris yang tersimpan. Saat server mulai, `loadHistory()` mengambil sampai
`ZSCORE_WINDOW` baris terakhir dari database agar grafik dan z-score langsung punya
riwayat (`analysis.go:54-68`).

## 4. Alur Rekap Harian (`<prefix>/status/daily`)

ESP8266 mengirim rekap tiap 30 detik dan setiap kali status siram berubah
(`code/smartgreenhouse.ino:201-210, 899-902`):

```json
{"light_seconds":3600,"water_count":2}
```

Handler `handleDailyStatus` ada di `subscriber.go:48-73`:

```go
func handleDailyStatus(_ paho.Client, msg paho.Message) {
	var p struct {
		LightSeconds *uint32 `json:"light_seconds"`
		WaterCount   *int    `json:"water_count"`
	}
	if err := json.Unmarshal(msg.Payload(), &p); err != nil {
		log.Printf("Payload status harian bukan JSON yang valid: %s", msg.Payload())
		return
	}

	status := map[string]any{}
	if p.LightSeconds != nil {
		status["light_seconds"] = *p.LightSeconds
	}
	if p.WaterCount != nil {
		status["water_count"] = *p.WaterCount
	}
	if len(status) == 0 {
		return
	}

	lightSec, waterCnt := SetDailyStatus(p.LightSeconds, p.WaterCount)
	SaveDailySummary(lightSec, waterCnt)

	websocket.H.Broadcast("daily", status)
}
```

`SetDailyStatus` menyimpan nilai gabungan terakhir di memori server. Setelah itu
`SaveDailySummary` melakukan **upsert** ke tabel `daily_summaries` berdasarkan kolom
`date` (`dashboard/app/services/mqtt/daily.go:15-37`):

```go
summary := models.DailySummary{
	Date:             time.Now().In(time.Local).Format("2006-01-02"),
	LightSeconds:     lightSeconds,
	LightTargetHours: GetLightTargetHours(),
	WaterCount:       waterCount,
	MaxWatering:      int(GetMaxWatering()),
}

err := config.DB.Clauses(clause.OnConflict{
	Columns: []clause.Column{{Name: "date"}},
	DoUpdates: clause.Assignments(map[string]any{
		"light_seconds":        summary.LightSeconds,
		"light_target_hours":   summary.LightTargetHours,
		"water_count":          summary.WaterCount,
		"max_watering_per_day": summary.MaxWatering,
		"updated_at":           time.Now(),
	}),
}).Create(&summary).Error
```

Artinya satu tanggal hanya punya satu baris. Nilai target cahaya dan batas siram diambil
dari tabel `greenhouse_settings` lewat `GetLightTargetHours()` dan `GetMaxWatering()`.

Tabel `daily_summaries` berisi:

| Kolom | Keterangan |
|---|---|
| `date` | Tanggal `YYYY-MM-DD`, unique |
| `light_seconds` | Total detik cahaya hari itu |
| `light_target_hours` | Target jam cahaya saat data disimpan |
| `water_count` | Jumlah siram hari itu |
| `max_watering_per_day` | Batas siram harian saat data disimpan |
| `created_at`, `updated_at` | Waktu dibuat/diperbarui |

## 5. Alur Status Aktuator (`<prefix>/actuators/<kode>/state`)

ESP8266 mengirim `ON` atau `OFF` setiap status relay berubah, dan saat reconnect
(`code/smartgreenhouse.ino:178-187`). Handler-nya di `subscriber.go:126-148`:

```go
func handleActuatorState(_ paho.Client, msg paho.Message) {
	parts := strings.Split(msg.Topic(), "/")
	if len(parts) < 2 {
		return
	}
	code := parts[len(parts)-2]

	on, ok := parseState(string(msg.Payload()))
	if !ok {
		log.Printf("Status aktuator tidak dikenal (%s): %s", code, msg.Payload())
		return
	}

	var actuator models.Actuator
	if err := config.DB.Where("code = ?", code).First(&actuator).Error; err != nil {
		log.Println("Aktuator tidak terdaftar di database:", code)
		return
	}

	if err := saveState(&actuator, on, "device"); err != nil {
		log.Println("Gagal menyimpan status aktuator:", err)
	}
}
```

`saveState` ada di `dashboard/app/services/mqtt/publisher.go:176-190`:

```go
func saveState(actuator *models.Actuator, on bool, source string) error {
	if actuator.State == on {
		return nil
	}

	if err := config.DB.Model(actuator).Update("state", on).Error; err != nil {
		return err
	}
	actuator.State = on

	config.DB.Create(&models.ActuatorLog{ActuatorID: actuator.ID, State: on, Source: source})

	websocket.H.Broadcast("actuator", actuator)
	return nil
}
```

Yang terjadi:

1. Cari baris di tabel `actuators` berdasarkan `code` (`pump`, `fan`, `light`).
2. Jika status sama dengan yang sudah tersimpan, tidak ada yang ditulis (mencegah log ganda).
3. Update kolom `state` di tabel `actuators`.
4. Insert baris baru ke `actuator_logs` dengan `source = "device"`.
5. Broadcast perubahan ke browser.

Saat perintah dikirim dari dashboard, `SetActuator` memakai `saveState` yang sama dengan
`source = "manual"` atau `"auto"`, sehingga perubahan dari sisi server juga tercatat.
Topik `<prefix>/actuators/<kode>/set` sendiri adalah topik keluar (server ke ESP8266),
bukan topik yang disimpan langsung.

## 6. Cara Dashboard Membaca Kembali Data

Data yang sudah masuk database dibaca melalui dua jalur: HTTP untuk data awal/riwayat,
dan WebSocket untuk data live.

### 6.1 HTTP API

| Endpoint | File | Query |
|---|---|---|
| `GET /api/sensors/latest` | `dashboard/app/http/controllers/api/sensor_controller.go:21-27` | `SELECT ... ORDER BY id DESC LIMIT 1` |
| `GET /api/sensors/history?limit=N` | `api/sensor_controller.go:38-79` | Ambil `N + ZSCORE_WINDOW` baris, hitung ulang MA/z-score per titik |
| `GET /api/greenhouse/daily` | `dashboard/app/services/mqtt/publisher.go:160-172` | Progres harian terakhir dari memori |
| `GET /api/status` | `api/sensor_controller.go:81-89` | Status MQTT + daftar aktuator dari database |

Selain API, halaman riwayat `/history` langsung query database di
`dashboard/app/http/controllers/sensor_controller.go:28-74` (tab sensor, log aktuator,
dan rekap harian dengan pagination 20 baris).

### 6.2 WebSocket

`dashboard/public/js/app.js:326-338` membuka koneksi ke `/ws` dan menangani event:

```js
socket.onmessage = (event) => {
  const msg = JSON.parse(event.data);
  if (msg.event === 'sensor') onSensor(msg.data);
  else if (msg.event === 'actuator') onActuator(msg.data);
  else if (msg.event === 'mqtt') renderMqttStatus(msg.data.connected);
  else if (msg.event === 'daily') applyDaily(msg.data);
};
```

Saat halaman dibuka, `app.js` memuat data awal:

- `loadHistory()` memanggil `/api/sensors/history` untuk mengisi grafik
  (`app.js:156-169`).
- `/api/sensors/latest` dipakai untuk status perangkat terakhir (online/offline).
- `/api/greenhouse/daily` dan `/api/greenhouse/limits` mengisi widget harian.
- Setelah itu semua pembaruan datang lewat WebSocket.

## 7. Konfigurasi yang Dibutuhkan

Contoh nilai ada di `dashboard/.env.example`:

```env
# Database MySQL
DB_HOST=127.0.0.1
DB_PORT=3306
DB_DATABASE=smart_greenhouse
DB_USERNAME=root
DB_PASSWORD=

# MQTT
MQTT_BROKER=tcp://broker.hivemq.com:1883
MQTT_CLIENT_ID=smart-greenhouse-web
MQTT_TOPIC_PREFIX=smartgreenhouse/kelompok678pemancinghandal123

# Simpan sensor paling cepat tiap N detik
SENSOR_SAVE_INTERVAL=10

# Analisis
MA_WINDOW=5
ZSCORE_WINDOW=30
ZSCORE_THRESHOLD=3
```

Syarat penting:

1. Database sudah dibuat:

   ```sql
   CREATE DATABASE smart_greenhouse;
   ```

2. `MQTT_TOPIC_PREFIX` di dashboard **sama persis** dengan `MQTT_PREFIX` di
   `code/smartgreenhouse.ino`.
3. Broker yang dipakai sama. Jika memakai broker publik, gunakan prefix unik agar tidak
   bertabrakan dengan perangkat lain.

## 8. Cara Menguji Alur MQTT ke Database

### 8.1 Jalankan dashboard

```powershell
cd dashboard
go run .
```

Di log akan terlihat:

```text
Database terhubung
Migrasi selesai
MQTT terhubung, prefix topic: smartgreenhouse/kelompok678pemancinghandal123
Subscribe: smartgreenhouse/kelompok678pemancinghandal123/sensors
Subscribe: smartgreenhouse/kelompok678pemancinghandal123/actuators/+/state
Subscribe: smartgreenhouse/kelompok678pemancinghandal123/status/daily
```

### 8.2 Publish payload uji

Dengan `mosquitto_pub` (pastikan terpasang):

```powershell
mosquitto_pub -h broker.hivemq.com -p 1883 `
  -t "smartgreenhouse/kelompok678pemancinghandal123/sensors" `
  -m '{"temperature":28.5,"humidity":70.2,"soil":45,"light":600}'
```

Atau gunakan aplikasi MQTTX dan publish JSON yang sama ke topik tersebut.

Karena ada throttle, tunggu minimal `SENSOR_SAVE_INTERVAL` detik (default 10 detik)
sebelum publish lagi jika ingin memastikan setiap payload tersimpan.

### 8.3 Cek database

```sql
USE smart_greenhouse;

SELECT id, temperature, humidity, soil, light, created_at
FROM sensor_readings
ORDER BY id DESC
LIMIT 10;

SELECT * FROM daily_summaries ORDER BY date DESC;
SELECT * FROM actuators;
SELECT * FROM actuator_logs ORDER BY id DESC LIMIT 10;
```

Jika baris baru muncul, alur MQTT -> subscriber -> GORM -> MySQL sudah berjalan.

### 8.4 Cek lewat API

Endpoint `/api/*` memerlukan login. Setelah login di browser, buka:

```text
http://localhost:3000/api/sensors/latest
http://localhost:3000/api/sensors/history?limit=30
```

Atau lewat PowerShell:

```powershell
$sess = $null
Invoke-WebRequest -Uri "http://localhost:3000/login" -Method Post `
  -Body @{email="admin@greenhouse.test"; password="password"} `
  -SessionVariable sess | Out-Null

(Invoke-WebRequest -Uri "http://localhost:3000/api/sensors/latest" -WebSession $sess).Content
```

## 9. Troubleshooting

| Gejala | Kemungkinan penyebab | Solusi |
|---|---|---|
| Log tidak menampilkan `Subscribe:` | Broker belum terhubung | Cek `MQTT_BROKER`, koneksi internet, dan log `MQTT terputus` |
| Subscribe berhasil, data tidak masuk | Prefix dashboard dan ESP berbeda | Samakan `MQTT_TOPIC_PREFIX` dengan `MQTT_PREFIX` di `.ino` |
| Log `Payload sensor bukan JSON yang valid` | Format publish salah | Kirim JSON valid dengan tanda kutip ganda |
| Log `Payload sensor belum lengkap` | Ada field yang tidak dikirim | Kirim keempat field: `temperature`, `humidity`, `soil`, `light` |
| Data live muncul, tabel tidak bertambah | Masih dalam interval throttle | Tunggu `SENSOR_SAVE_INTERVAL` detik atau kirim ulang setelah interval |
| Error `Gagal terhubung ke database` | MySQL mati / kredensial salah | Cek `DB_*` di `.env` dan pastikan database sudah dibuat |
| Status aktuator tidak tersimpan | `code` tidak ada di tabel `actuators` | Cek hasil seeder atau isi tabel `actuators` |
| Rekap harian tidak berubah | ESP belum mengirim `status/daily` | Cek topik dan koneksi MQTT perangkat |

## 10. Ringkasan Jawaban Singkat

- **Yang mengambil data:** bukan browser, melainkan subscriber Go di
  `dashboard/app/services/mqtt/subscriber.go`.
- **Cara mengambil:** `mqtt.Connect()` mendaftarkan `OnConnectHandler`, lalu
  `subscribeAll()` subscribe ke `<prefix>/sensors`, `<prefix>/status/daily`, dan
  `<prefix>/actuators/+/state` dengan QoS 1.
- **Tempat menyimpan:**
  - `sensor_readings` lewat `config.DB.Create()` di `handleSensor`.
  - `daily_summaries` lewat upsert `OnConflict` di `SaveDailySummary`.
  - `actuators` + `actuator_logs` lewat `saveState`.
- **Kapan disimpan:** data sensor dibatasi `SENSOR_SAVE_INTERVAL` (default 10 detik),
  rekap harian di-upsert setiap pesan, status aktuator hanya saat berubah.
- **Cara dashboard menampilkan:** data awal dari `/api/sensors/history` dan
  `/api/sensors/latest`, lalu update real-time lewat WebSocket `/ws`.
