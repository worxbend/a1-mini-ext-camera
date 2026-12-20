# Chapter 1: 3D Printing & Assembling Your Camera

> *"Before we touch a single line of software, let's build something you can hold in your hand."*

In this chapter, you will 3D-print the ultra-compact, passively cooled **A1Mini-PiZero-Cam** enclosure on your Bambu Lab A1 mini, assemble the M12 camera and Raspberry Pi Zero 2 W inside it without snapping any fragile ribbon latches, and clip it right onto your printer's X-axis boom arm.

---

## Step 1.1 — Download & Slice the Enclosure

The enclosure CAD files live in the companion repository:
[`w0rxbend/FreeCAD-Projects/A1Mini-PiZero-Cam`](https://github.com/w0rxbend/FreeCAD-Projects/tree/main/A1Mini-PiZero-Cam).

1. Download the ready-to-slice print plate:
   - **Recommended:** `exports/print/A1Mini_PiZero_Cam_PrintPlate.3mf` (fits all 7 parts on one `180 × 180 mm` A1 mini bed — only ~25.3 g of filament total!).
2. Open the `.3mf` file in **Bambu Studio** or **OrcaSlicer**.
3. Apply these exact print settings:

| Setting | Value | Why It Matters |
|---|---|---|
| **Filament** | **PETG** *(best)* or **Matte PLA / PLA+** | PETG resists warm air near a 60–80 °C heated print bed without creeping |
| **Nozzle / Layer height** | `0.4 mm` nozzle, **`0.16 mm`** layers | Keeps the Ø10 mm ball sphere smooth and the 18-flute lens bezel super crisp |
| **Wall loops** | **`4 walls`** | Makes the Ø5.4 mm ball-adapter neck **100% solid plastic** so it never snaps when you pop it into the socket! |
| **Infill** | `25%` Gyroid | Strong, light, and even |
| **Supports** | **OFF (None!)** | Every single part sits 100% flat on `Z = 0` with zero overhangs |

> **💡 TIP:** Want a cool two-tone studio camera look? Print the `lens_bezel` ring separately in a contrasting accent color (like orange, red, or silver) while printing `case_front` and `case_rear` in matte black or charcoal gray!

![Ready-to-Slice 180 x 180 mm A1 Mini Print Plate](images/08_print_plate_180x180.png)
*Figure 1.1 — All 7 support-free parts arranged flat on a single 180 × 180 mm Bambu Lab A1 mini print plate (~25.3 g total).*

---

## Step 1.2 — Meet Your 7 Printed Parts

Once your A1 mini plays its cheerful "print finished" chime and the bed cools, peel off the plate and lay out your parts:

1. **`case_front`** — Sculpted front shell with the 5-slot intake louver wave, four small M2 camera standoffs, and four taller M2.5 corner towers.
2. **`lens_bezel`** — 18-flute knurled cinema-style accent collar that snaps over the front lens bore.
3. **`case_rear`** — Ventilated rear shell with 40-pin GPIO headroom, bottom recessed pockets for Mini-HDMI & Micro-USB, a semicircular thumb-scoop for the microSD card, and a flush rear anti-rotation pocket.
4. **The Zero-Guesswork Fit Kit (4 rear adapters — you only mount ONE of these!):**
   - `ball_adapter_10_0mm` — Standard Ø10.0 mm ball for the i-BoxIt 4-prong socket (try this one first!).
   - `ball_adapter_9_8mm` — Slightly smaller (`-0.2 mm`) if your existing socket printed tight.
   - `ball_adapter_10_2mm` — Slightly larger (`+0.2 mm`) if your socket is loose or worn.
   - `filament_hinge_adapter` — Twin `1.75 mm` filament-pin hinge backplate if you prefer transferring the ball stud from an older ESP32-CAM mount.

| Front Shell — Prime-Lens Collar & 5-Slot Intake Louver Wave | Rear Shell — Chimney Vents, Ball Mount, MicroSD Scoop & Ports |
|---|---|
| ![Front Case Detail](images/02_case_front_detail.png) | ![Rear Case Ball and Ports](images/03_case_rear_ball_and_ports.png) |
*Figure 1.2 — Front and rear exterior details of the finished enclosure.*

---

## Step 1.3 — Test-Fit Your Ball Adapter *Before* Assembly

Do this right now while the adapter is just a bare piece of plastic — it's ten times easier than wrestling an assembled Raspberry Pi!

1. Snap **`ball_adapter_10_0mm`** into the 4-prong Ø10 mm socket on your A1 mini's X-axis hex-hole arm.
2. Pivot it around ±35°. It should click in firmly and hold its aim without drooping under vibration.
   - Too tight to snap in? Try **`ball_adapter_9_8mm`**.
   - Too loose / sags when you tap the arm? Try **`ball_adapter_10_2mm`**.
3. Pop your winning adapter back off the arm so we can bolt it to `case_rear`.

| Snap-In Engagement with Existing 4-Prong Ball Socket | Full ±35° Multi-Axis Articulation Profile |
|---|---|
| ![Ball Socket Connection](images/04_ball_socket_connection.png) | ![Side Profile Articulation](images/07_side_profile_articulation.png) |
*Figure 1.3 — How the rear Ø10 mm ball adapter seats into the i-BoxIt X-axis boom socket.*

---

## Step 1.4 — Bolt the Ball Adapter onto `case_rear`

1. Look inside `case_rear`: right below the big 40-pin GPIO cutout, you will see **two hexagonal pockets**.
2. Drop **2 × M3 hex nuts** into those inside pockets (tweezers help; press them flush so they sit completely recessed below the Pi Zero SoC).
3. Flip `case_rear` over and seat your chosen ball adapter into the rectangular **anti-rotation register pocket** on the back.
4. Thread **2 × M3 × 8 mm SHCS** through the adapter into the captive hex nuts and snug them firmly with a `2.5 mm` hex key.

> **⚠️ WATCH OUT!** Never use screws longer than `8 mm` here — longer M3 screws could protrude past the nuts and touch the back of the Raspberry Pi PCB!

---

## Step 1.5 — Mount the M12 Camera Module into `case_front`

> **⚠️ WATCH OUT (Static Electricity!):** Touch a bare metal surface (like a computer case or metal desk leg) before handling the camera PCB or Pi Zero 2 W, and hold circuit boards by their edges.

1. Unscrew the protective cap from your M12 lens (leave the lens screwed into its holder — we'll fine-focus it in Chapter 5 once live video is on screen!).
2. Line up the M12 camera PCB's four corners over the four **M2 standoffs** inside `case_front`, making sure the **lens barrel passes cleanly through the front Ø14.5 mm bore** and the **15-pin CSI connector edge** aligns toward the curved CSI ribbon bay.
3. Fasten the camera PCB with **4 × M2 × 5 mm** (or `6 mm`) screws. Turn them just until snug — remember you're threading into 3D-printed plastic, not steel!
4. Press the knurled **`lens_bezel`** collar onto the front of `case_front` around the lens opening.

---

## Step 1.6 — Connect the Fragile CSI Ribbon Cable (Read Slowly!)

This is the single most common place beginners get tripped up on Raspberry Pi cameras. Take 60 calm seconds here and you'll nail it on the first try.

![CSI Camera Ribbon Cable Orientation Guide](images/fig_csi_ribbon_guide.jpg)
*Figure 1.4 — Exact CSI ribbon orientation: silver contacts face DOWN toward the green PCB on BOTH ends, with a smooth curved U-loop (never creased flat).*

1. **Camera end (15-pin):** Gently lift/pull the dark plastic retaining clip on the camera's CSI socket by ~1 mm (do *not* yank it off!). Slide the wider 15-pin end of the FFC ribbon straight in with the **shiny silver contacts facing the camera PCB** (away from the plastic retaining tab). Push the clip back down evenly until it clicks.
2. **Pi Zero 2 W end (22-pin):** On the narrow right-hand edge of the Pi Zero 2 W, gently pull the tiny dark latch outward ~1 mm with two fingernails (one on each side). Slide the narrower 22-pin end in straight with the **shiny silver contacts facing DOWN toward the Pi Zero green PCB** (blue stiffener facing UP toward the black latch). Gently press the latch back in evenly.
3. Give the ribbon a *feather-light* tug — it shouldn't slip out at all.

> **⚠️ WATCH OUT!** Never crease or fold a CSI FFC ribbon flat like paper — it has microscopic copper traces inside that can crack! The `A1Mini-PiZero-Cam` case was specifically designed with a **`6.6 mm` curved CSI ribbon loop bay** so the cable makes a smooth, happy U-turn.

---

## Step 1.7 — Close the Electronics Sandwich

Before closing the shell, leave the microSD slot empty for now (we'll flash the card in Chapter 2, and `case_rear` has an external thumb-scoop so you can pop the microSD card in and out anytime without unscrewing the case!).

| Exploded Front Stack-Up (Lens → Front Shell → M12 Cam → Pi Zero 2 W) | Exploded Rear Stack-Up (40-Pin GPIO Headroom, Captive M3 Nuts & Ball) |
|---|---|
| ![Exploded Front Assembly](images/05_exploded_front.png) | ![Exploded Rear GPIO Assembly](images/06_exploded_rear_gpio.png) |
*Figure 1.5 — Internal stack-up order before tightening the four rear M2.5 × 20 mm screws.*

1. Lay `case_front` face-down on a soft cloth or silicone mat.
2. Gently curl the CSI ribbon into the curved loop bay and lower the **Raspberry Pi Zero 2 W** onto the four corner M2.5 towers:
   - The Pi's **component side / 40-pin GPIO header** faces **UP** (toward `case_rear`).
   - The **Micro-USB PWR, Micro-USB OTG, and Mini-HDMI ports** line up with the bottom recessed openings.
   - The **MicroSD slot** aligns with the left-hand thumb-scoop edge.
3. Lower **`case_rear`** straight down over the Pi Zero 2 W, making sure the CSI ribbon isn't pinched between the walls. The two halves should meet flush with zero force.
4. Flip the enclosure over and insert **4 × M2.5 × 20 mm SHCS** through the four rear counterbores, straight through the Pi Zero's mounting holes, and into `case_front`'s towers. Tighten gently in a criss-cross (X) pattern until snug.

---

## Step 1.8 — Mount onto Your Bambu Lab A1 Mini & Plan Cable Routing

1. Snap the rear Ø10 mm ball adapter into your A1 mini's X-axis hex-hole socket and aim the lens roughly at the center of the build plate.
2. Plug your **Micro-USB power cable** into the **PWR** port (the right-most Micro-USB port on the Pi Zero 2 W, farthest from the Mini-HDMI port — **not** the center USB OTG port, though PWR is clearly labeled on the PCB).
3. Route the power cable neatly along the X-axis gantry/toolhead cable chain with a little slack, then **manually move the X-axis and Z-axis to their extremes** (with the printer powered off) to confirm the USB cable never snags, pinches, or pulls on the Pi's Micro-USB jack.

> **💡 TIP:** Do **not** plug the Pi into wall power yet! Let's flash the operating system onto the microSD card first in Chapter 2.

![Completed Camera Mounted on A1 Mini X-Axis Arm](images/01_hero_on_existing_arm.png)
*Figure 1.6 — Assembled enclosure snapped onto the Bambu Lab A1 mini X-axis boom arm.*

---

## ✅ Chapter 1 Checkpoint

Before moving on, verify:
- [ ] All four M2.5 screws sit flush in `case_rear` and nothing rattles when gently shaken.
- [ ] The microSD slot is clearly reachable through the side thumb-scoop.
- [ ] The camera clicks firmly onto the A1 mini ball socket and holds its angle.
- [ ] The Micro-USB power cable moves freely across the printer's full X and Z travel.

Awesome hardware build! Now let's give your Pi Zero 2 W a brain in **[Chapter 2: Flashing Raspberry Pi OS Lite (64-Bit)](02-flashing-raspberry-pi-os.md)**.
