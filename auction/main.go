package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const maxAuctionImageSize = 5 << 20

type auctionState struct {
	item         string
	currentPrice int64
	lastBidder   string
	imageData    string
	bids         []auctionBid
	active       bool
}

type auctionBid struct {
	name  string
	price int64
}

var (
	currentAuction    auctionState
	completedAuctions []auctionState
	auctionMu         sync.Mutex
)

func main() {
	http.Handle("/style.css", http.FileServer(http.Dir(".")))
	http.HandleFunc("/", mainPageHandler)
	http.HandleFunc("/createAuction", startAuctionHandler)
	http.HandleFunc("/runAuction", runAuctionHandler)

	fmt.Println("Сервер на: http://localhost:8080")
	http.ListenAndServe(":8080", nil)
}

func mainPageHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	auctionMu.Lock()
	auctions := append([]auctionState(nil), completedAuctions...)
	auctionMu.Unlock()

	var history strings.Builder
	if len(auctions) == 0 {
		history.WriteString("<li>Завершённых аукционов пока нет</li>")
	} else {
		for i := len(auctions) - 1; i >= 0; i-- {
			auction := auctions[i]
			winner := "Победителя нет"
			if auction.lastBidder != "" {
				winner = html.EscapeString(auction.lastBidder)
			}
			fmt.Fprintf(&history, "<li><strong>%s</strong>: итоговая цена %d, победитель: %s</li>", html.EscapeString(auction.item), auction.currentPrice, winner)
		}
	}

	fmt.Fprintf(w, `
		<link rel="stylesheet" href="style.css">
        <form action="/createAuction" method="POST">
            <button type="submit">Начать аукцион</button>
        </form>
        <h2>История аукционов</h2>
        <ol>%s</ol>
    `, history.String())
}

func startAuctionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Метод не поддерживается", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, `
		<link rel="stylesheet" href="style.css">
		<form action="/runAuction" method="POST" enctype="multipart/form-data">
			<input type="text" name="item" placeholder="Название товара" required>
			<input type="number" name="startingPrice" placeholder="Начальная цена" min="1" step="1" required>
			<label class="drop-zone" id="drop-zone">
				<input class="image-input" id="auction-image" type="file" name="image" accept="image/png,image/jpeg,image/gif">
				<span class="drop-zone-title">Перетащите фото сюда</span>
				<span>или нажмите, чтобы выбрать PNG, JPG или GIF (до 5 МБ)</span>
				<img class="image-preview" id="image-preview" alt="Предпросмотр фото" hidden>
			</label>
			<button type="submit">Запустить аукцион</button>
		</form>
		<script>
			const dropZone = document.getElementById("drop-zone");
			const imageInput = document.getElementById("auction-image");
			const preview = document.getElementById("image-preview");
			const dropTitle = dropZone.querySelector(".drop-zone-title");

			function showImage(file) {
				if (!file) return;
				dropTitle.textContent = file.name;
				preview.src = URL.createObjectURL(file);
				preview.hidden = false;
			}

			imageInput.addEventListener("change", () => showImage(imageInput.files[0]));
			["dragenter", "dragover"].forEach((eventName) => {
				dropZone.addEventListener(eventName, (event) => {
					event.preventDefault();
					dropZone.classList.add("is-dragging");
				});
			});
			["dragleave", "drop"].forEach((eventName) => {
				dropZone.addEventListener(eventName, (event) => {
					event.preventDefault();
					dropZone.classList.remove("is-dragging");
				});
			});
			dropZone.addEventListener("drop", (event) => {
				imageInput.files = event.dataTransfer.files;
				showImage(imageInput.files[0]);
			});
		</script>
	`)
}

func runAuctionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Метод не поддерживается", http.StatusMethodNotAllowed)
		return
	}

	isMultipart := strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
	if isMultipart {
		r.Body = http.MaxBytesReader(w, r.Body, maxAuctionImageSize+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, "Не удалось прочитать данные формы или фото слишком большое", http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
	} else if err := r.ParseForm(); err != nil {
		http.Error(w, "Не удалось прочитать данные формы", http.StatusBadRequest)
		return
	}

	item := strings.TrimSpace(r.FormValue("item"))
	startingPrice := strings.TrimSpace(r.FormValue("startingPrice"))
	if item != "" || startingPrice != "" {
		price, err := strconv.ParseInt(startingPrice, 10, 64)
		if item == "" || err != nil || price <= 0 {
			http.Error(w, "Укажите товар и начальную цену больше нуля", http.StatusBadRequest)
			return
		}

		imageData, err := readAuctionImage(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		auctionMu.Lock()
		currentAuction = auctionState{item: item, currentPrice: price, imageData: imageData, active: true}
		state := snapshotAuctionLocked()
		auctionMu.Unlock()

		writeAuctionPage(w, state, "")
		return
	}

	if r.FormValue("action") == "finish" {
		auctionMu.Lock()
		if !currentAuction.active {
			auctionMu.Unlock()
			http.Error(w, "Аукцион уже завершён или не запущен", http.StatusConflict)
			return
		}
		currentAuction.active = false
		state := snapshotAuctionLocked()
		completedAuctions = append(completedAuctions, state)
		auctionMu.Unlock()

		writeAuctionPage(w, state, "Аукцион завершён")
		return
	}

	bidder := strings.TrimSpace(r.FormValue("name"))
	newPrice, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("newPrice")), 10, 64)
	if bidder == "" || err != nil || newPrice <= 0 {
		http.Error(w, "Укажите имя и новую цену больше нуля", http.StatusBadRequest)
		return
	}

	auctionMu.Lock()
	if !currentAuction.active {
		auctionMu.Unlock()
		http.Error(w, "Аукцион завершён или не запущен", http.StatusConflict)
		return
	}
	if newPrice <= currentAuction.currentPrice {
		state := snapshotAuctionLocked()
		auctionMu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		writeAuctionPage(w, state, "Новая цена должна быть выше текущей")
		return
	}

	currentAuction.currentPrice = newPrice
	currentAuction.lastBidder = bidder
	currentAuction.bids = append(currentAuction.bids, auctionBid{name: bidder, price: newPrice})
	state := snapshotAuctionLocked()
	auctionMu.Unlock()

	writeAuctionPage(w, state, "Ставка принята")
}

func snapshotAuctionLocked() auctionState {
	state := currentAuction
	state.bids = append([]auctionBid(nil), currentAuction.bids...)
	return state
}

func readAuctionImage(r *http.Request) (string, error) {
	file, _, err := r.FormFile("image")
	if err == http.ErrMissingFile || err == http.ErrNotMultipart {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("Не удалось прочитать фото")
	}
	defer file.Close()

	imageData, err := io.ReadAll(io.LimitReader(file, maxAuctionImageSize+1))
	if err != nil {
		return "", fmt.Errorf("Не удалось прочитать фото")
	}
	if len(imageData) > maxAuctionImageSize {
		return "", fmt.Errorf("Фото должно быть не больше 5 МБ")
	}

	config, format, err := image.DecodeConfig(bytes.NewReader(imageData))
	if err != nil || config.Width <= 0 || config.Height <= 0 ||
		config.Width > 12000 || config.Height > 12000 ||
		int64(config.Width)*int64(config.Height) > 40000000 {
		return "", fmt.Errorf("Выберите корректное изображение PNG, JPG или GIF разумного размера")
	}

	return "data:image/" + format + ";base64," + base64.StdEncoding.EncodeToString(imageData), nil
}

func writeAuctionPage(w http.ResponseWriter, state auctionState, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	status := "Активный"
	if !state.active {
		status = "Завершённый"
	}
	var controls strings.Builder
	if state.active {
		controls.WriteString(`
		<link rel="stylesheet" href="style.css">
        <form action="/runAuction" method="POST">
            <label>Имя <input type="text" name="name" required></label>
            <label>Новая цена <input type="number" name="newPrice" min="1" step="1" required></label>
            <button type="submit">Сделать ставку</button>
        </form>
        <form action="/runAuction" method="POST">
            <input type="hidden" name="action" value="finish">
            <button type="submit">Завершить аукцион</button>
        </form>
    `)
	} else {
		controls.WriteString(`
		<form action="/" method="GET">
			<button type="submit">На главную</button>
		</form>
	`)
	}

	var history strings.Builder
	if len(state.bids) == 0 {
		history.WriteString("<li>Пока нет ставок</li>")
	} else {
		for _, bid := range state.bids {
			fmt.Fprintf(&history, "<li>%s: %d</li>", html.EscapeString(bid.name), bid.price)
		}
	}

	var imageMarkup strings.Builder
	if state.imageData != "" {
		fmt.Fprintf(&imageMarkup, `<img class="auction-image" src="%s" alt="Фото товара: %s">`,
			html.EscapeString(state.imageData), html.EscapeString(state.item))
	}

	fmt.Fprintf(w, `
		<link rel="stylesheet" href="style.css">
        <h1>Аукцион: %s</h1>
		%s
		<p>Статус: %s</p>
        <p>Текущая цена: %d</p>
        <p>Последняя ставка: %s</p>
        <p>%s</p>
        <h2>История ставок</h2>
        <ol>%s</ol>
		%s
	`, html.EscapeString(state.item), imageMarkup.String(), status, state.currentPrice, html.EscapeString(state.lastBidder), html.EscapeString(message), history.String(), controls.String())
}
