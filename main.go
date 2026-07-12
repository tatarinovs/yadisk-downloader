package main

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

const (
	yaDiskUploadAPI   = "https://cloud-api.yandex.net/v1/disk/resources/upload"
	yaDiskDownloadAPI = "https://cloud-api.yandex.net/v1/disk/resources/download"
	yaDiskResourceAPI = "https://cloud-api.yandex.net/v1/disk/resources"
	yaDiskFolder      = "/yadisk-downloader"
)

type apiResponse struct {
	Href      string `json:"href"`
	Method    string `json:"method"`
	Error     string `json:"error"`
	Message   string `json:"message"`
	Templated bool   `json:"templated"`
}

type resourceInfo struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Md5  string `json:"md5"`
	Path string `json:"path"`
}

type resourceResponse struct {
	Embedded struct {
		Items []resourceInfo `json:"items"`
	} `json:"_embedded"`
	Md5  string `json:"md5"`
	Type string `json:"type"`
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadUrl string `json:"browser_download_url"`
	} `json:"assets"`
}

type downloadTask struct {
	URL       string
	Subfolder string
	Tag       string
}

func main() {
	log.SetOutput(os.Stdout)
	log.Println("Starting yadisk-downloader...")

	token := os.Getenv("YANDEX_TOKEN")
	if token == "" {
		log.Fatal("ERROR: YANDEX_TOKEN environment variable is not set. Please set it before running.")
	}

	log.Printf("Ensuring root folder '%s' exists on Yandex Disk...", yaDiskFolder)
	if err := createYandexFolder(token, yaDiskFolder); err != nil {
		log.Printf("Folder creation status: %v (it might already exist)", err)
	}

	remoteUrlsFile := yaDiskFolder + "/urls.txt"
	log.Printf("Fetching URLs list from '%s'...", remoteUrlsFile)
	urls, err := readURLsFromYandexDisk(token, remoteUrlsFile)
	if err != nil {
		log.Fatalf("ERROR: Failed to read %s from Yandex Disk: %v\nMake sure the file exists on your Yandex Disk!", remoteUrlsFile, err)
	}

	if len(urls) == 0 {
		log.Println("No URLs found to download (or file is empty). Exiting.")
		return
	}
	log.Printf("Found %d URL(s) to process.", len(urls))

	tmpDir := "tmp_downloads"
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		log.Fatalf("ERROR: Failed to create temp directory: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	for _, rawURL := range urls {
		log.Printf("Processing line: %s", rawURL)

		tasks, err := resolveDownloadURLs(rawURL)
		if err != nil {
			log.Printf("  [!] Failed to resolve %s: %v", rawURL, err)
			continue
		}

		for _, task := range tasks {
			remoteDir := yaDiskFolder
			if task.Subfolder != "" {
				remoteDir = yaDiskFolder + "/" + task.Subfolder
				createYandexFolder(token, remoteDir) // ensure exists
			}

			fileName := getFileNameFromURL(task.URL)
			if task.Tag != "" {
				fileName = fmt.Sprintf("[%s] %s", task.Tag, fileName)
			}
			remotePath := remoteDir + "/" + fileName

			// 1. Check if we need to download it at all
			if task.Tag != "" {
				// GitHub release: Check if this EXACT version file already exists on Yandex Disk
				presentFiles, err := cleanOldVersionsAndCheck(token, remoteDir, task.Tag)
				if err != nil {
					log.Printf("  [!] Failed to check remote folder: %v", err)
				} else if presentFiles[fileName] {
					log.Printf("  [*] File '%s' already exists in %s. Skipping download.", fileName, remoteDir)
					continue
				}
			}

			// 2. Download file on VPS
			filePath, err := downloadFile(task.URL, tmpDir, fileName)
			if err != nil {
				log.Printf("  [!] Failed to download %s: %v", task.URL, err)
				continue
			}
			
			// 3. For raw files without a tag, check if remote MD5 matches local MD5
			if task.Tag == "" {
				localMD5, err := computeMD5(filePath)
				if err == nil {
					remoteMD5, err := getRemoteFileMD5(token, remotePath)
					if err == nil && localMD5 == remoteMD5 {
						log.Printf("  [*] Remote file %s has same MD5. Skipping upload.", remotePath)
						continue
					}
				}
			}

			log.Printf("  [*] Downloaded to VPS. Uploading %s...", fileName)

			// 4. Upload to Yandex Disk
			err = uploadToYandexDisk(filePath, remotePath, token)
			if err != nil {
				log.Printf("  [!] Failed to upload %s to Yandex Disk: %v", remotePath, err)
			} else {
				log.Printf("  [+] Successfully uploaded %s to Yandex Disk", remotePath)
			}
		}
	}
	log.Println("All tasks completed.")
}

func resolveDownloadURLs(rawURL string) ([]downloadTask, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	if u.Host == "github.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 {
			owner := parts[0]
			repo := parts[1]

			isDirectDownload := false
			for _, p := range parts {
				if p == "download" || p == "archive" || p == "raw" {
					isDirectDownload = true
					break
				}
			}

			if !isDirectDownload {
				apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", owner, repo)
				log.Printf("  [*] Resolving GitHub latest release for %s/%s...", owner, repo)
				
				assetURLs, tag, err := fetchLatestGitHubAssets(apiURL)
				if err != nil {
					return nil, err
				}

				var tasks []downloadTask
				for _, dl := range assetURLs {
					tasks = append(tasks, downloadTask{
						URL:       dl,
						Subfolder: repo,
						Tag:       tag,
					})
				}
				return tasks, nil
			}
		}
	}

	return []downloadTask{{URL: rawURL, Subfolder: "", Tag: ""}}, nil
}

func fetchLatestGitHubAssets(apiURL string) ([]string, string, error) {
	resp, err := http.Get(apiURL)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var release ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, "", err
	}

	var downloadURLs []string
	for _, asset := range release.Assets {
		name := strings.ToLower(asset.Name)
		if strings.HasSuffix(name, ".apk") || strings.HasSuffix(name, ".exe") {
			downloadURLs = append(downloadURLs, asset.BrowserDownloadUrl)
		}
	}

	if len(downloadURLs) == 0 {
		return nil, "", fmt.Errorf("no .apk or .exe files found in the latest release")
	}
	return downloadURLs, release.TagName, nil
}

// cleanOldVersionsAndCheck looks at the remote folder.
// Returns a map of filenames that exist with the targetTag.
// Deletes any files that have a [tag] in their name but NOT the target tag.
func cleanOldVersionsAndCheck(token, remoteDir, targetTag string) (map[string]bool, error) {
	reqURL := fmt.Sprintf("%s?path=%s", yaDiskResourceAPI, url.QueryEscape(remoteDir))
	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API status %d", resp.StatusCode)
	}

	var resResp resourceResponse
	if err := json.NewDecoder(resp.Body).Decode(&resResp); err != nil {
		return nil, err
	}

	tagPrefix := fmt.Sprintf("[%s]", targetTag)
	presentFiles := make(map[string]bool)

	for _, item := range resResp.Embedded.Items {
		if item.Type == "file" {
			if strings.HasPrefix(item.Name, "[") {
				if strings.HasPrefix(item.Name, tagPrefix) {
					presentFiles[item.Name] = true
				} else {
					// Different tag! Delete it.
					log.Printf("  [*] Found older version '%s'. Deleting...", item.Name)
					deleteRemoteFile(token, item.Path)
				}
			}
		}
	}

	return presentFiles, nil
}

func getRemoteFileMD5(token, remotePath string) (string, error) {
	reqURL := fmt.Sprintf("%s?path=%s", yaDiskResourceAPI, url.QueryEscape(remotePath))
	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("not found or error")
	}

	var resResp resourceResponse
	if err := json.NewDecoder(resp.Body).Decode(&resResp); err != nil {
		return "", err
	}

	return resResp.Md5, nil
}

func deleteRemoteFile(token, remotePath string) {
	reqURL := fmt.Sprintf("%s?path=%s&permanently=true", yaDiskResourceAPI, url.QueryEscape(remotePath))
	req, _ := http.NewRequest("DELETE", reqURL, nil)
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

func createYandexFolder(token, folderPath string) error {
	reqURL := fmt.Sprintf("%s?path=%s", yaDiskResourceAPI, url.QueryEscape(folderPath))
	req, err := http.NewRequest("PUT", reqURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func readURLsFromYandexDisk(token, remoteFilePath string) ([]string, error) {
	reqURL := fmt.Sprintf("%s?path=%s", yaDiskDownloadAPI, url.QueryEscape(remoteFilePath))
	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API returned status %d", resp.StatusCode)
	}

	var dlResp apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&dlResp); err != nil {
		return nil, err
	}

	fileResp, err := http.Get(dlResp.Href)
	if err != nil {
		return nil, err
	}
	defer fileResp.Body.Close()

	var urls []string
	scanner := bufio.NewScanner(fileResp.Body)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			urls = append(urls, line)
		}
	}
	return urls, scanner.Err()
}

func getFileNameFromURL(rawURL string) string {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "downloaded_file.bin"
	}
	fileName := path.Base(parsedURL.Path)
	if fileName == "/" || fileName == "." || fileName == "" {
		return "downloaded_file.bin"
	}
	return fileName
}

func downloadFile(rawURL, destDir, fileName string) (string, error) {
	filePath := path.Join(destDir, fileName)

	out, err := os.Create(filePath)
	if err != nil {
		return "", err
	}
	defer out.Close()

	resp, err := http.Get(rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("bad status: %s", resp.Status)
	}

	_, err = io.Copy(out, resp.Body)
	if err != nil {
		return "", err
	}

	return filePath, nil
}

func computeMD5(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := md5.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func uploadToYandexDisk(localFilePath, remotePath, token string) error {
	reqURL := fmt.Sprintf("%s?path=%s&overwrite=true", yaDiskUploadAPI, url.QueryEscape(remotePath))
	
	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "OAuth "+token)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API returned status %d", resp.StatusCode)
	}

	var uploadResp apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return err
	}

	file, err := os.Open(localFilePath)
	if err != nil {
		return err
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		return err
	}

	uploadReq, err := http.NewRequest(uploadResp.Method, uploadResp.Href, file)
	if err != nil {
		return err
	}
	uploadReq.Header.Set("Content-Type", "application/octet-stream")
	uploadReq.ContentLength = fileInfo.Size()

	uploadResponse, err := client.Do(uploadReq)
	if err != nil {
		return err
	}
	defer uploadResponse.Body.Close()

	if uploadResponse.StatusCode != http.StatusCreated && uploadResponse.StatusCode != http.StatusOK && uploadResponse.StatusCode != http.StatusAccepted {
		return fmt.Errorf("upload failed with status %d", uploadResponse.StatusCode)
	}

	return nil
}
