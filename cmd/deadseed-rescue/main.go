package main

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"deadseed-rescue/internal/baidu"
	"deadseed-rescue/internal/clouddl"
	"deadseed-rescue/internal/qbittorrent"
	"deadseed-rescue/internal/saveanna"
	"deadseed-rescue/internal/scanner"
	"deadseed-rescue/internal/share"
	"deadseed-rescue/internal/torrent"
)

const version = "0.3.4-go"

func safeJoin(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || (len(rel) > 1 && rel[1] == ':') {
		return "", fmt.Errorf("unsafe path: %s", rel)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(absRoot, filepath.FromSlash(rel))
	r, err := filepath.Rel(absRoot, target)
	if err != nil {
		return "", err
	}
	if r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes root: %s", rel)
	}
	return target, nil
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	case string:
		t := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func isHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

type rescueRecord struct {
	InfoHash       string `json:"info_hash"`
	File           string `json:"file"`
	ContentMD5     string `json:"content_md5"`
	Size           int64  `json:"size"`
	Status         string `json:"status"`
	Errno          int    `json:"errno,omitempty"`
	ReturnType     int    `json:"return_type,omitempty"`
	RemotePath     string `json:"remote_path,omitempty"`
	FsID           int64  `json:"fs_id,omitempty"`
	VerifiedPieces string `json:"verified_pieces,omitempty"`
	MD5OK          bool   `json:"md5_ok,omitempty"`
	Backup         string `json:"backup,omitempty"`
	Message        string `json:"message,omitempty"`
	Timestamp      int64  `json:"timestamp"`
}

func main() {
	if len(os.Args) < 2 {
		if err := runInteractiveDoubleClick(); err != nil {
			fmt.Fprintf(os.Stderr, "\n启动失败: %v\n", err)
			fmt.Print("按回车键退出...")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			os.Exit(1)
		}
		return
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "-v", "--version", "version":
		fmt.Printf("deadseed-rescue %s\n", version)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	case "login-check":
		err = cmdLoginCheck(args)
	case "scan":
		err = cmdScan(args)
	case "rescue", "probe":
		err = cmdRescue(cmd, args)
	case "offline-add":
		err = cmdOfflineAdd(args)
	case "offline-list":
		err = cmdOfflineList(args)
	case "offline-query":
		err = cmdOfflineQuery(args)
	case "offline-cancel":
		err = cmdOfflineCancel(args)
	case "export-share":
		err = cmdExportShare(args)
	case "import-share":
		err = cmdImportShare(args)
	case "verify":
		err = cmdVerify(args)
	case "saveanna-assets":
		err = cmdSaveAnnaAssets(args)
	case "saveanna-register":
		err = cmdSaveAnnaRegister(args)
	case "saveanna-map":
		err = cmdSaveAnnaMap(args)
	case "saveanna-fetch":
		err = cmdSaveAnnaFetch(args)
	case "saveanna-submit":
		err = cmdSaveAnnaSubmit(args)
	case "ui":
		err = cmdWebUI(args)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Printf(`deadseed-rescue %s (Go single-binary edition)

Usage: deadseed-rescue <command> [flags]

Core commands:
  login-check        Verify Baidu Netdisk cookie (prints uk & uname only)
  scan               Scan qBittorrent for rescuable dead partial torrents
  probe              Probe Baidu rapid-upload hit rate from a manifest
  rescue             Dual-mode rescue: --mode=seed (API download+verify+seed) or --mode=share (rapid-upload+share link)
  offline-add        Add magnet/ed2k/http(s)/torrent task via Baidu cloud_dl API
  offline-list       List offline download tasks via Baidu cloud_dl API
  offline-query      Query offline task status by IDs (--ids 1,2)
  offline-cancel     Cancel an offline task (--id 1)
  export-share       Create Baidu share link + portable .deadseed.json manifest
  import-share       Verify/list/transfer a Baidu share link or .deadseed.json
  verify             Stream-verify local files against a .torrent SHA1 table
  ui                 Launch built-in local Web UI (default http://127.0.0.1:18920)

101.saveanna.ru integration:
  saveanna-assets    Show exact frontend JS paths, auth routes, and pan dir convention
  saveanna-register  POST /account/register to obtain a secret key / session
  saveanna-map       Download GET /map/data.json and filter dead/critical torrents
  saveanna-fetch     Mode 1: fetch approved Baidu share links for a BTIH or MD5
  saveanna-submit    Mode 2: submit Baidu share link + note (empty honeypot) to site
`, version)
}

func makeBaidu(cookieFile string) (*baidu.Client, error) {
	bduss, stoken := baidu.LoadCookie(cookieFile)
	if bduss == "" {
		return nil, fmt.Errorf("missing Baidu credentials (set BAIDU_BDUSS env or pass --cookie-file)")
	}
	return baidu.New(bduss, stoken), nil
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func cmdLoginCheck(args []string) error {
	fs := flag.NewFlagSet("login-check", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Cookie file path")
	_ = fs.Parse(args)
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	acc, err := c.VerifyAccount()
	if err != nil {
		return err
	}
	fmt.Printf("OK: Baidu Netdisk login valid (uk=%d uname=%q stoken=%v)\n", acc.UK, acc.Uname, c.HasSToken())
	return nil
}

func cmdScan(args []string) error {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	qbURL := fs.String("qb-url", "http://127.0.0.1:8080", "qBittorrent WebUI URL")
	qbUser := fs.String("qb-user", os.Getenv("QB_USER"), "qBittorrent username")
	qbPass := fs.String("qb-pass", os.Getenv("QB_PASS"), "qBittorrent password")
	hashes := fs.String("hashes", "", "Comma-separated info hashes")
	md5MapFile := fs.String("md5-map", "", "Optional JSON mapping path/name -> md5")
	workers := fs.Int("workers", 8, "Concurrent API workers")
	minSize := fs.Int64("min-size", torrent.SliceBytes, "Minimum file size bytes")
	maxSize := fs.Int64("max-size", 0, "Maximum file size bytes (0=unlimited)")
	allowMissing := fs.Bool("allow-missing-first-piece", false, "Allow missing first piece")
	outPath := fs.String("output", "", "Write candidate manifest JSON")
	_ = fs.Parse(args)

	var md5Map map[string]string
	if *md5MapFile != "" {
		var err error
		md5Map, err = scanner.LoadMD5Map(*md5MapFile)
		if err != nil {
			return err
		}
	}
	var only []string
	if strings.TrimSpace(*hashes) != "" {
		for _, h := range strings.Split(*hashes, ",") {
			if t := strings.TrimSpace(h); t != "" {
				only = append(only, t)
			}
		}
	}
	qb := qbittorrent.New(*qbURL, *qbUser, *qbPass)
	if err := qb.Login(); err != nil {
		return err
	}
	summary, cands, err := scanner.ScanQBittorrent(qb, scanner.ScanOptions{
		Workers:           *workers,
		MinSize:           *minSize,
		MaxSize:           *maxSize,
		RequireFirstPiece: !*allowMissing,
		MD5Map:            md5Map,
		OnlyHashes:        only,
	})
	if err != nil {
		return err
	}
	printJSON(summary)
	if *outPath != "" {
		if err := scanner.WriteManifest(*outPath, summary, cands); err != nil {
			return err
		}
		fmt.Printf("Saved %d candidates to %s\n", len(cands), *outPath)
	}
	return nil
}

func cmdRescue(cmdName string, args []string) error {
	fs := flag.NewFlagSet(cmdName, flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	mode := fs.String("mode", "seed", "Mode: 'seed' (download+verify+seed) or 'share' (rapid-upload+share link)")
	manifest := fs.String("manifest", "", "Candidate manifest JSON produced by scan")
	dataRoot := fs.String("data-root", "", "Override partial files root directory")
	saveDir := fs.String("save-dir", saveanna.DefaultPanDir, "Baidu cloud folder")
	downloadDir := fs.String("download-dir", "", "Output download directory (mode=seed)")
	torrentDir := fs.String("torrent-dir", "", "Directory with <hash>.torrent for SHA1 verification")
	pcsgoBin := fs.String("pcsgo-bin", "", "Optional BaiduPCS-Go path (recommended when dlink returns 9019/31326)")
	skipPrecreate := fs.Bool("skip-precreate", false, "mode=seed: skip precreate and download directly from <save-dir>/<md5>")
	stageDir := fs.String("stage-dir", "", "mode=seed: isolated staging directory for downloaded files before verify+replace")
	backupDir := fs.String("backup-dir", "", "mode=seed: back up existing partial file to <backup-dir>/<hash16>/<file> before --replace")
	maxConsecErr := fs.Int("max-consec-errors", 10, "mode=seed: circuit-breaker abort after N consecutive errors (0=disable)")
	replaceBack := fs.Bool("replace", false, "Replace original partial file after SHA1 check")
	allowUnverified := fs.Bool("allow-unverified", false, "Allow --replace without full SHA1 verification (unsafe)")
	recheck := fs.Bool("recheck", false, "Trigger qBittorrent recheck after replace")
	qbURL := fs.String("qb-url", "http://127.0.0.1:8080", "qBittorrent WebUI URL")
	qbUser := fs.String("qb-user", os.Getenv("QB_USER"), "qBittorrent username")
	qbPass := fs.String("qb-pass", os.Getenv("QB_PASS"), "qBittorrent password")
	statePath := fs.String("state", "", "JSONL checkpoint path for resume")
	limit := fs.Int("limit", 0, "Max candidates to process (0=all)")
	delay := fs.Duration("delay", 400*time.Millisecond, "Delay between precreate calls")
	shareOut := fs.String("share-manifest", "", "mode=share: export .deadseed.json manifest path")
	sharePwd := fs.String("share-pwd", "", "mode=share: 4-char extraction code (auto if empty)")
	submitSite := fs.Bool("submit-site", false, "mode=share: submit generated share link to 101.saveanna.ru")
	siteURL := fs.String("site-url", saveanna.DefaultBaseURL, "Target SaveAnna base URL")
	siteKey := fs.String("site-key", os.Getenv("SAVEANNA_KEY"), "Optional SaveAnna secret key")
	_ = fs.Parse(args)

	if *manifest == "" {
		return fmt.Errorf("--manifest is required")
	}
	isProbe := cmdName == "probe"
	runMode := strings.ToLower(strings.TrimSpace(*mode))
	if runMode != "seed" && runMode != "share" {
		return fmt.Errorf("--mode must be 'seed' or 'share'")
	}
	if *skipPrecreate && (isProbe || runMode != "seed") {
		return fmt.Errorf("--skip-precreate is only valid with rescue --mode=seed")
	}
	if *skipPrecreate && *pcsgoBin == "" {
		return fmt.Errorf("--skip-precreate requires --pcsgo-bin (since no fs_id is fetched from precreate)")
	}
	var client *baidu.Client
	var uk int64
	if !*skipPrecreate {
		var cerr error
		client, cerr = makeBaidu(*cookieFile)
		if cerr != nil {
			return cerr
		}
		uk, cerr = client.GetUK()
		if cerr != nil {
			return cerr
		}
	} else {
		client = baidu.New("", "")
	}
	cands, err := scanner.LoadManifest(*manifest)
	if err != nil {
		return err
	}
	done := loadDoneKeys(*statePath)

	counts := map[string]int{"HIT": 0, "MISS": 0, "RESCUED": 0, "SKIP": 0, "ERROR": 0, "RESUMED": 0}
	var savedEntries []share.DistributionEntry
	var recheckSet = map[string]bool{}
	var qbClient *qbittorrent.Client
	qbLoggedIn := false
	flushRecheck := func(hash string) {
		if !*recheck || hash == "" || !recheckSet[hash] {
			return
		}
		if qbClient == nil {
			qbClient = qbittorrent.New(*qbURL, *qbUser, *qbPass)
		}
		if !qbLoggedIn {
			if err := qbClient.Login(); err != nil {
				fmt.Fprintf(os.Stderr, "WARN qb login: %v\n", err)
				return
			}
			qbLoggedIn = true
		}
		if err := qbClient.Recheck(hash); err != nil {
			fmt.Fprintf(os.Stderr, "WARN qb recheck %s: %v\n", hash, err)
		} else {
			fmt.Printf("RECHECK %s ok\n", hash)
		}
		delete(recheckSet, hash)
	}
	curHash := ""
	consecErr := 0
	var circuitBreakErr error
	processed := 0

	for _, c := range cands {
		if *limit > 0 && processed >= *limit {
			break
		}
		key := c.InfoHash + "|" + strings.ToLower(c.ContentMD5)
		if done[key] {
			counts["RESUMED"]++
			continue
		}
		if !isProbe && runMode == "seed" && curHash != "" && c.InfoHash != curHash {
			flushRecheck(curHash)
		}
		curHash = c.InfoHash
		root := c.SavePath
		if *dataRoot != "" {
			root = *dataRoot
		}
		localPath, sjErr := safeJoin(root, c.File)
		if sjErr != nil {
			counts["SKIP"]++
			appendRecord(*statePath, rescueRecord{InfoHash: c.InfoHash, File: c.File, ContentMD5: c.ContentMD5, Size: c.Size, Status: "SKIP", Message: sjErr.Error(), Timestamp: time.Now().Unix()})
			processed++
			continue
		}

		remotePath := baidu.NormalizeRemotePath(strings.TrimRight(*saveDir, "/") + "/" + c.ContentMD5)
		var res baidu.PrecreateResult
		if *skipPrecreate {
			res = baidu.PrecreateResult{Status: "HIT", ReturnType: 2, RemotePath: remotePath}
		} else {
			if _, err := os.Stat(localPath); err != nil {
				counts["SKIP"]++
				appendRecord(*statePath, rescueRecord{InfoHash: c.InfoHash, File: c.File, ContentMD5: c.ContentMD5, Size: c.Size, Status: "SKIP", Message: "file missing", Timestamp: time.Now().Unix()})
				processed++
				continue
			}
			headLen := c.Size
			if headLen > torrent.SliceBytes {
				headLen = torrent.SliceBytes
			}
			f, err := os.Open(localPath)
			if err != nil {
				counts["ERROR"]++
				processed++
				continue
			}
			head := make([]byte, headLen)
			n, rerr := io.ReadFull(f, head)
			f.Close()
			if rerr != nil || int64(n) < headLen {
				counts["SKIP"]++
				processed++
				continue
			}
			sum := md5.Sum(head)
			sliceMD5 := hex.EncodeToString(sum[:])
			ts, off, _, ok := baidu.FindProofTimestamp(uk, c.ContentMD5, c.Size, []baidu.Span{{Start: 0, End: headLen}}, 20000, 3500, 0)
			if !ok {
				counts["SKIP"]++
				processed++
				continue
			}
			pLen := c.Size
			if pLen > baidu.ProofBytes {
				pLen = baidu.ProofBytes
			}
			if off < 0 || pLen < 0 || off+pLen > int64(len(head)) {
				counts["SKIP"]++
				processed++
				continue
			}
			proof := head[off : off+pLen]
			var perr error
			res, perr = client.Precreate(remotePath, c.Size, c.ContentMD5, sliceMD5, proof, ts, nil, 3)
			if perr != nil {
				counts["ERROR"]++
				appendRecord(*statePath, rescueRecord{InfoHash: c.InfoHash, File: c.File, ContentMD5: c.ContentMD5, Size: c.Size, Status: "ERROR", Message: perr.Error(), Timestamp: time.Now().Unix()})
				processed++
				if !isProbe && runMode == "seed" && *maxConsecErr > 0 {
					consecErr++
					if consecErr >= *maxConsecErr {
						appendRecord(*statePath, rescueRecord{Status: "CIRCUIT_BREAK", Message: fmt.Sprintf("%d consecutive errors", consecErr), Timestamp: time.Now().Unix()})
						circuitBreakErr = fmt.Errorf("circuit breaker triggered after %d consecutive errors", consecErr)
						break
					}
				}
				continue
			}
		}
		status := res.Status
		msg := res.ErrMsg
		verified := ""
		md5OK := false
		backupPath := ""
		if res.Status == "HIT" {
			fsID := res.FsID
			savedEntries = append(savedEntries, share.DistributionEntry{
				InfoHash: c.InfoHash, File: c.File, Size: c.Size,
				ContentMD5: c.ContentMD5, RemotePath: res.RemotePath, FsID: &fsID,
			})
			if !isProbe && runMode == "seed" {
				if !isHexLen(c.ContentMD5, 32) {
					status = "ERROR"
					msg = "invalid content MD5"
				} else {
					dest := localPath + ".rescue_tmp"
					cleanupDest := true
					if !*replaceBack && *downloadDir != "" {
						dest = filepath.Join(*downloadDir, c.ContentMD5)
						cleanupDest = false
					} else if *stageDir != "" {
						_ = os.MkdirAll(*stageDir, 0o755)
						dest = filepath.Join(*stageDir, c.ContentMD5+".rescue_tmp")
					}
					dlPath, dlErr := client.DownloadToFile(res.RemotePath, dest, res.FsID, *pcsgoBin, c.Size)
					if dlErr != nil || dlPath == "" {
						status = "ERROR"
						msg = fmt.Sprintf("download failed: %v", dlErr)
					} else {
						okReplace := *allowUnverified
						verifyReason := ""
						if *torrentDir != "" && isHexLen(c.InfoHash, 40) {
							tp := filepath.Join(*torrentDir, c.InfoHash+".torrent")
							meta, merr := torrent.ParseTorrent(tp)
							if merr != nil {
								verifyReason = "torrent parse failed: " + merr.Error()
							} else {
								entry := meta.FindFile(c.File)
								if entry == nil && len(meta.Files) == 1 {
									entry = &meta.Files[0]
								}
								if entry == nil {
									verifyReason = "file entry not found in torrent: " + c.File
								} else {
									vr, verr := torrent.VerifyFileInside(meta, *entry, dest, c.ContentMD5)
									if verr != nil {
										verifyReason = verr.Error()
									} else {
										verified = fmt.Sprintf("%d/%d", vr.InsideOk, vr.InsideTotal)
										md5OK = vr.MD5OK
										okReplace = vr.OK || *allowUnverified
										if !vr.OK {
											verifyReason = vr.Reason
										}
									}
								}
							}
						} else if *replaceBack && !*allowUnverified {
							// Even without --torrent-dir, still require streaming full-file MD5 match.
							if actual, merr := torrent.ComputeFileMD5(dest); merr == nil {
								md5OK = strings.EqualFold(actual, c.ContentMD5)
								okReplace = md5OK
								if !md5OK {
									verifyReason = fmt.Sprintf("md5 mismatch: got %s want %s", actual, c.ContentMD5)
								}
							} else {
								verifyReason = merr.Error()
							}
						}
						if *replaceBack {
							if okReplace {
								if *backupDir != "" {
									if _, serr := os.Stat(localPath); serr == nil {
										hPrefix := c.InfoHash
										if len(hPrefix) > 16 {
											hPrefix = hPrefix[:16]
										}
										if bp, berr := safeJoin(*backupDir, filepath.Join(hPrefix, c.File)); berr == nil {
											if cerr := copyFile(localPath, bp); cerr != nil {
												fmt.Fprintf(os.Stderr, "WARN backup %s: %v\n", bp, cerr)
											} else {
												backupPath = bp
											}
										}
									}
								}
								_ = os.MkdirAll(filepath.Dir(localPath), 0o755)
								if err := os.Rename(dest, localPath); err == nil {
									status = "RESCUED"
									recheckSet[c.InfoHash] = true
								} else if cerr := copyFile(dest, localPath); cerr != nil {
									status = "ERROR"
									msg = cerr.Error()
								} else if rerr := os.Remove(dest); rerr != nil {
									status = "ERROR"
									msg = rerr.Error()
								} else {
									status = "RESCUED"
									recheckSet[c.InfoHash] = true
								}
							} else {
								if cleanupDest {
									_ = os.Remove(dest)
								}
								status = "ERROR"
								if verifyReason != "" {
									msg = "verify failed: " + verifyReason
								} else {
									msg = "SHA1 verify failed (" + verified + ")"
								}
							}
						} else {
							status = "RESCUED"
						}
					}
				}
			}
		}
		counts[status]++
		appendRecord(*statePath, rescueRecord{
			InfoHash: c.InfoHash, File: c.File, ContentMD5: c.ContentMD5, Size: c.Size,
			Status: status, Errno: res.Errno, ReturnType: res.ReturnType,
			RemotePath: res.RemotePath, FsID: res.FsID, VerifiedPieces: verified,
			MD5OK: md5OK, Backup: backupPath, Message: msg, Timestamp: time.Now().Unix(),
		})
		processed++
		if !isProbe && runMode == "seed" {
			if status == "ERROR" {
				consecErr++
				if *maxConsecErr > 0 && consecErr >= *maxConsecErr {
					appendRecord(*statePath, rescueRecord{Status: "CIRCUIT_BREAK", Message: fmt.Sprintf("%d consecutive errors", consecErr), Timestamp: time.Now().Unix()})
					circuitBreakErr = fmt.Errorf("circuit breaker triggered after %d consecutive errors", consecErr)
					break
				}
			} else if status == "RESCUED" {
				consecErr = 0
			}
		}
		if *delay > 0 && !*skipPrecreate {
			time.Sleep(*delay)
		}
	}

	if !isProbe && runMode == "seed" && curHash != "" {
		flushRecheck(curHash)
	}
	if *recheck && len(recheckSet) > 0 {
		for h := range recheckSet {
			flushRecheck(h)
		}
	}

	var shareFatal error
	// Mode 2: create share link & optionally submit to 101.saveanna.ru
	if !isProbe && runMode == "share" && len(savedEntries) > 0 {
		var fsIDs []int64
		for _, e := range savedEntries {
			if e.FsID != nil && *e.FsID > 0 {
				fsIDs = append(fsIDs, *e.FsID)
			}
		}
		if len(fsIDs) > 0 {
			sl, serr := share.CreateShareLink(client, fsIDs, *sharePwd, 0, "deadseed-rescue")
			if serr != nil {
				var se *share.ShareError
				if errors.As(serr, &se) {
					switch se.Errno {
					case 110:
						fmt.Fprintf(os.Stderr, "ERROR share errno=110 daily limit: %v\n", serr)
						shareFatal = serr
					case -1:
						fmt.Fprintf(os.Stderr, "ERROR share errno=-1 account banned: %v\n", serr)
						shareFatal = serr
					case 115:
						fmt.Fprintf(os.Stderr, "WARN share errno=115 banned file: %v\n", serr)
					default:
						fmt.Fprintf(os.Stderr, "WARN create share link errno=%d: %v\n", se.Errno, serr)
					}
				} else {
					fmt.Fprintf(os.Stderr, "WARN create share link: %v\n", serr)
				}
			} else {
				m := share.BuildManifest("deadseed-rescue", savedEntries, &sl)
				if *shareOut != "" {
					if err := share.SaveManifest(*shareOut, m); err != nil {
						fmt.Fprintf(os.Stderr, "WARN save share manifest: %v\n", err)
					}
				}
				fmt.Println(share.FormatShareText(m))
				if *submitSite {
					sa := saveanna.New(*siteURL)
					if *siteKey != "" {
						if _, err := sa.Login(*siteKey, ""); err != nil {
							fmt.Fprintf(os.Stderr, "WARN saveanna login: %v\n", err)
						}
					}
					byHash := map[string]share.DistributionEntry{}
					for _, e := range savedEntries {
						if e.InfoHash != "" {
							byHash[e.InfoHash] = e
						}
					}
					for h, e := range byHash {
						note := saveanna.FormatNote(sl.Pwd, h, e.File, *saveDir)
						sr, err := sa.SubmitTorrentShare(h, saveanna.ShareSubmission{ShareURL: sl.Link, Note: note})
						fmt.Printf("saveanna submit %s: ok=%v msg=%s err=%v\n", h, sr.Success, sr.Message, err)
					}
				}
			}
		}
	}

	printJSON(counts)
	if circuitBreakErr != nil {
		return circuitBreakErr
	}
	if shareFatal != nil {
		return fmt.Errorf("share link creation failed: %w", shareFatal)
	}
	return nil
}

func cmdOfflineAdd(args []string) error {
	fs := flag.NewFlagSet("offline-add", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	rawURL := fs.String("url", "", "magnet:/ed2k://http(s):// or cloud .torrent path (required)")
	saveDir := fs.String("save-dir", saveanna.DefaultPanDir, "Baidu save directory")
	taskType := fs.Int("type", 0, "0=auto, 1=HTTP/ed2k, 2=BT torrent path, 4=magnet")
	selectedIdx := fs.String("selected-idx", "", "Optional file indices for multi-file magnet/BT")
	_ = fs.Parse(args)
	if *rawURL == "" {
		return fmt.Errorf("--url is required")
	}
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	res, err := clouddl.AddTask(c, *rawURL, *saveDir, *taskType, *selectedIdx)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdOfflineList(args []string) error {
	fs := flag.NewFlagSet("offline-list", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	_ = fs.Parse(args)
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	res, err := clouddl.ListTasks(c)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdOfflineQuery(args []string) error {
	fs := flag.NewFlagSet("offline-query", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	idsArg := fs.String("ids", "", "Comma-separated task IDs (required)")
	_ = fs.Parse(args)
	var ids []int64
	for _, p := range strings.Split(*idsArg, ",") {
		if n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("--ids requires at least one numeric task_id")
	}
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	res, err := clouddl.QueryTasks(c, ids)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdOfflineCancel(args []string) error {
	fs := flag.NewFlagSet("offline-cancel", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	id := fs.Int64("id", 0, "Task ID to cancel (required)")
	_ = fs.Parse(args)
	if *id <= 0 {
		return fmt.Errorf("--id is required")
	}
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	res, err := clouddl.CancelTask(c, *id)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdExportShare(args []string) error {
	fs := flag.NewFlagSet("export-share", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	statePath := fs.String("state", "", "JSONL checkpoint file")
	fsIDsArg := fs.String("fs-ids", "", "Comma-separated fs_ids")
	title := fs.String("title", "deadseed-rescue", "Manifest title")
	pwd := fs.String("pwd", "", "4-char extraction code")
	period := fs.Int("period", 0, "0=permanent, 1/7/30 days")
	noAPI := fs.Bool("no-share-api", false, "Export manifest without calling Baidu share API")
	out := fs.String("output", "", "Save .deadseed.json manifest path")
	_ = fs.Parse(args)

	var entries []share.DistributionEntry
	if *statePath != "" {
		var err error
		entries, err = share.LoadEntriesFromJSONL(*statePath)
		if err != nil {
			return err
		}
	}
	var ids []int64
	if strings.TrimSpace(*fsIDsArg) != "" {
		for _, p := range strings.Split(*fsIDsArg, ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil && n > 0 {
				ids = append(ids, n)
				if len(entries) == 0 {
					v := n
					entries = append(entries, share.DistributionEntry{File: p, FsID: &v})
				}
			}
		}
	} else {
		for _, e := range entries {
			if e.FsID != nil && *e.FsID > 0 {
				ids = append(ids, *e.FsID)
			}
		}
	}
	var sl *share.ShareLink
	if !*noAPI {
		c, err := makeBaidu(*cookieFile)
		if err != nil {
			return err
		}
		created, err := share.CreateShareLink(c, ids, *pwd, *period, *title)
		if err != nil {
			return err
		}
		sl = &created
	}
	m := share.BuildManifest(*title, entries, sl)
	if *out != "" {
		if err := share.SaveManifest(*out, m); err != nil {
			return err
		}
	}
	fmt.Println(share.FormatShareText(m))
	return nil
}

func cmdImportShare(args []string) error {
	fs := flag.NewFlagSet("import-share", flag.ExitOnError)
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file")
	rawURL := fs.String("url", "", "Baidu share URL or Chinese snippet")
	pwdOverride := fs.String("pwd", "", "Override extraction code")
	manifestPath := fs.String("manifest", "", "Optional .deadseed.json manifest")
	destDir := fs.String("dest-dir", saveanna.DefaultPanDir, "Destination folder in your Baidu account")
	listOnly := fs.Bool("list-only", false, "List only, do not transfer")
	_ = fs.Parse(args)

	urlText := *rawURL
	pwd := *pwdOverride
	var manifestShareID int64
	if *manifestPath != "" {
		m, err := share.LoadManifest(*manifestPath)
		if err != nil {
			return err
		}
		if urlText == "" {
			urlText = m.ShareURL
		}
		if pwd == "" {
			pwd = m.SharePwd
		}
		if m.ShareID != nil {
			manifestShareID = *m.ShareID
		}
	}
	surl, parsedPwd, err := share.ParseShareURL(urlText)
	if err != nil {
		return err
	}
	if pwd == "" {
		pwd = parsedPwd
	}
	c, err := makeBaidu(*cookieFile)
	if err != nil {
		return err
	}
	randsk := ""
	if pwd != "" {
		randsk, err = share.VerifySharePwd(c, surl, pwd)
		if err != nil {
			return err
		}
	}
	info, err := share.ListShareInfo(c, surl, randsk, "/", 1, 100)
	if err != nil {
		return err
	}
	printJSON(info)
	if *listOnly {
		return nil
	}
	var ids []int64
	if list, ok := info["list"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if v, ok := anyToInt64(m["fs_id"]); ok && v > 0 {
					ids = append(ids, v)
				}
			}
		}
	}
	shareID := manifestShareID
	if v, ok := anyToInt64(info["share_id"]); ok && v > 0 {
		shareID = v
	}
	var fromUK int64
	if v, ok := anyToInt64(info["uk"]); ok && v > 0 {
		fromUK = v
	}
	res, err := share.TransferShare(c, shareID, fromUK, ids, *destDir, randsk, surl)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdVerify(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: deadseed-rescue verify <torrent> <root>")
	}
	meta, err := torrent.ParseTorrent(args[0])
	if err != nil {
		return err
	}
	ok, total, err := torrent.VerifyTorrentFiles(meta, args[1])
	if err != nil {
		return err
	}
	fmt.Printf("Torrent: %s (%s)\nVerified: %d/%d pieces match SHA1\n", meta.Name, meta.InfoHash, ok, total)
	if ok != total {
		return fmt.Errorf("verification incomplete")
	}
	return nil
}

func cmdSaveAnnaAssets(args []string) error {
	fs := flag.NewFlagSet("saveanna-assets", flag.ExitOnError)
	baseURL := fs.String("site-url", saveanna.DefaultBaseURL, "SaveAnna base URL")
	_ = fs.Parse(args)
	printJSON(saveanna.DefaultAssets(*baseURL))
	return nil
}

func cmdSaveAnnaRegister(args []string) error {
	fs := flag.NewFlagSet("saveanna-register", flag.ExitOnError)
	baseURL := fs.String("site-url", saveanna.DefaultBaseURL, "SaveAnna base URL")
	next := fs.String("next", "", "Optional redirect path")
	_ = fs.Parse(args)
	sa := saveanna.New(*baseURL)
	res, err := sa.Register(*next)
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func cmdSaveAnnaMap(args []string) error {
	fs := flag.NewFlagSet("saveanna-map", flag.ExitOnError)
	baseURL := fs.String("site-url", saveanna.DefaultBaseURL, "SaveAnna base URL")
	danger := fs.String("danger", "dead", "dead|critical|endangered|all")
	limit := fs.Int("limit", 20, "Number of entries to display")
	out := fs.String("output", "", "Save filtered JSON to path")
	_ = fs.Parse(args)
	sa := saveanna.New(*baseURL)
	md, err := sa.FetchMapData()
	if err != nil {
		return err
	}
	items := saveanna.FilterDead(md, *danger)
	fmt.Printf("Total=%d Filtered(%s)=%d\n", len(md.Torrents), *danger, len(items))
	show := items
	if *limit > 0 && len(show) > *limit {
		show = show[:*limit]
	}
	for _, it := range show {
		fmt.Printf("  %-10s | %6.2f GB | seeds=%d | %s | %s\n", it.Danger, it.SizeGB, it.Seeders, it.BTIH, it.Name)
	}
	if *out != "" {
		b, _ := json.MarshalIndent(items, "", "  ")
		return os.WriteFile(*out, b, 0o644)
	}
	return nil
}

func cmdSaveAnnaFetch(args []string) error {
	fs := flag.NewFlagSet("saveanna-fetch", flag.ExitOnError)
	baseURL := fs.String("site-url", saveanna.DefaultBaseURL, "SaveAnna base URL")
	btih := fs.String("btih", "", "Torrent BTIH")
	md5Hex := fs.String("md5", "", "Book MD5")
	btihs := fs.String("btihs", "", "Optional comma-separated btihs for book query")
	_ = fs.Parse(args)
	sa := saveanna.New(*baseURL)
	var cards []saveanna.ShareCard
	var err error
	if *btih != "" {
		cards, _, err = sa.FetchTorrentShares(*btih)
	} else if *md5Hex != "" {
		cards, _, err = sa.FetchBookShares(*md5Hex, *btihs)
	} else {
		return fmt.Errorf("specify --btih or --md5")
	}
	if err != nil {
		return err
	}
	printJSON(cards)
	return nil
}

func cmdSaveAnnaSubmit(args []string) error {
	fs := flag.NewFlagSet("saveanna-submit", flag.ExitOnError)
	baseURL := fs.String("site-url", saveanna.DefaultBaseURL, "SaveAnna base URL")
	key := fs.String("key", os.Getenv("SAVEANNA_KEY"), "Optional account secret key")
	btih := fs.String("btih", "", "Torrent BTIH (Form A)")
	md5Hex := fs.String("md5", "", "Book MD5 (Form B)")
	shareURL := fs.String("share-url", "", "Baidu Netdisk share URL (required)")
	pwd := fs.String("pwd", "", "4-char extraction code (written into note)")
	note := fs.String("note", "", "Optional extra note")
	panDir := fs.String("pan-dir", saveanna.DefaultPanDir, "Cloud folder hint")
	alias := fs.String("alias", "", "Optional public pseudonym")
	email := fs.String("email", "", "Optional private reviewer email")
	_ = fs.Parse(args)

	if *shareURL == "" {
		return fmt.Errorf("--share-url is required")
	}
	sa := saveanna.New(*baseURL)
	if *key != "" {
		if _, err := sa.Login(*key, ""); err != nil {
			return err
		}
	}
	fullNote := strings.TrimSpace(*note)
	if fullNote == "" {
		fullNote = saveanna.FormatNote(*pwd, *btih, *md5Hex, *panDir)
	} else if *pwd != "" && !strings.Contains(fullNote, *pwd) {
		fullNote = "提取码：" + *pwd + "\n" + fullNote
	}
	sub := saveanna.ShareSubmission{
		ShareURL: *shareURL, Note: fullNote, Email: *email,
		UseAlias: strings.TrimSpace(*alias) != "", Alias: *alias,
		BTIH: *btih, BTIHs: *btih,
	}
	var res saveanna.SubmitResult
	var err error
	if *md5Hex != "" {
		res, err = sa.SubmitBookShare(*md5Hex, sub)
	} else if *btih != "" {
		res, err = sa.SubmitTorrentShare(*btih, sub)
	} else {
		return fmt.Errorf("specify --btih or --md5")
	}
	if err != nil {
		return err
	}
	printJSON(res)
	return nil
}

func loadDoneKeys(path string) map[string]bool {
	done := map[string]bool{}
	if path == "" {
		return done
	}
	f, err := os.Open(path)
	if err != nil {
		return done
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r rescueRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			if r.Status == "HIT" || r.Status == "MISS" || r.Status == "RESCUED" {
				done[r.InfoHash+"|"+strings.ToLower(r.ContentMD5)] = true
			}
		}
	}
	return done
}

func appendRecord(path string, r rescueRecord) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(r)
	_, _ = f.Write(append(b, '\n'))
}

func copyFile(src, dst string) error {
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
